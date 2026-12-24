// Package exam implements the timed practice exams (CKAD, CKA): the task
// package that is downloaded from ITDrills, its strict validation, the
// graders and the scoring. The CLI contains no task texts; they come with the
// package. Grading is local: rules decide, nothing is uploaded.
package exam

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/itdrills/kubedrill/internal/sim"
)

// Formats of the index and of a package.
const (
	IndexFormat   = "kubedrill-exams/v1"
	PackageFormat = "kubedrill-exam/v1"
)

// Limits of a package; anything larger is rejected.
const (
	MaxPackageBytes = 4 << 20
	MaxIndexBytes   = 256 << 10
	MaxFiles        = 64
	MaxFileBytes    = 256 << 10
	MaxTasks        = 100
	MaxSetup        = 100
	maxMinutes      = 600
)

// Text is a text in both languages.
type Text struct {
	DE string `json:"de"`
	EN string `json:"en"`
}

// In returns the text in a language ("de" or "en").
func (t Text) In(lang string) string {
	if lang == "de" {
		return t.DE
	}
	return t.EN
}

// Lines are lines of text in both languages.
type Lines struct {
	DE []string `json:"de"`
	EN []string `json:"en"`
}

// In returns the lines in a language.
func (l Lines) In(lang string) []string {
	if lang == "de" {
		return l.DE
	}
	return l.EN
}

// Area is a domain of the exam with its weight in percent.
type Area struct {
	ID     string `json:"id"`
	Weight int    `json:"weight"`
	Title  Text   `json:"title"`
}

// Check is one check point of a task. Points of a check with Keep are only
// given together with another fulfilled check: they are met from the start.
type Check struct {
	ID     string `json:"id"`
	Points int    `json:"points"`
	Keep   bool   `json:"keep"`
	DE     string `json:"de"`
	EN     string `json:"en"`
}

// In returns the description in a language.
func (c Check) In(lang string) string {
	if lang == "de" {
		return c.DE
	}
	return c.EN
}

// Solution is the sample solution of a task.
type Solution struct {
	Files map[string]string `json:"files"`
	Run   []string          `json:"run"`
}

// Task is one task of the exam.
type Task struct {
	ID        string    `json:"id"`
	Area      string    `json:"area"`
	Minutes   int       `json:"minutes"`
	Namespace string    `json:"namespace"`
	Chapter   string    `json:"chapter,omitempty"`
	Title     Text      `json:"title"`
	Text      Lines     `json:"text"`
	Hints     Lines     `json:"hints"`
	Checks    []Check   `json:"checks"`
	Solution  *Solution `json:"solution,omitempty"`
}

// Total is the number of points of the task.
func (t *Task) Total() int {
	n := 0
	for _, c := range t.Checks {
		n += c.Points
	}
	return n
}

// Exam is a task package (format kubedrill-exam/v1).
type Exam struct {
	Format     string            `json:"format"`
	ID         string            `json:"id"`
	Version    string            `json:"version"`
	Target     int               `json:"target"`
	ClusterAge string            `json:"cluster_age"`
	World      string            `json:"world"`
	Areas      []Area            `json:"areas"`
	Setup      []string          `json:"setup"`
	Files      map[string]string `json:"files"`
	Tasks      []Task            `json:"tasks"`
}

// Task returns a task by id.
func (e *Exam) Task(id string) *Task {
	for i := range e.Tasks {
		if e.Tasks[i].ID == id {
			return &e.Tasks[i]
		}
	}
	return nil
}

// Area returns an area by id.
func (e *Exam) Area(id string) *Area {
	for i := range e.Areas {
		if e.Areas[i].ID == id {
			return &e.Areas[i]
		}
	}
	return nil
}

// IndexEntry announces one exam.
type IndexEntry struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Title   Text   `json:"title"`
}

// Index lists the available exams (format kubedrill-exams/v1).
type Index struct {
	Format string       `json:"format"`
	Exams  []IndexEntry `json:"exams"`
}

var (
	idRe      = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	versionRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	dnsLabel  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

// decodeStrict decodes exactly one JSON value; unknown fields are errors.
func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data after the JSON document")
	}
	return nil
}

// ParseIndex decodes and validates an index.
func ParseIndex(data []byte) (*Index, error) {
	if len(data) > MaxIndexBytes {
		return nil, fmt.Errorf("exam index larger than %d bytes", MaxIndexBytes)
	}
	var ix Index
	if err := decodeStrict(data, &ix); err != nil {
		return nil, fmt.Errorf("exam index: %w", err)
	}
	if ix.Format != IndexFormat {
		return nil, fmt.Errorf("exam index: unsupported format %q (expected %s): update KubeDrill", ix.Format, IndexFormat)
	}
	seen := map[string]bool{}
	for _, e := range ix.Exams {
		if !idRe.MatchString(e.ID) || len(e.ID) > 40 {
			return nil, fmt.Errorf("exam index: invalid exam id %q", e.ID)
		}
		if seen[e.ID] {
			return nil, fmt.Errorf("exam index: exam %q listed twice", e.ID)
		}
		seen[e.ID] = true
		if !versionRe.MatchString(e.Version) {
			return nil, fmt.Errorf("exam index: invalid version %q of %s", e.Version, e.ID)
		}
		if e.Title.DE == "" || e.Title.EN == "" {
			return nil, fmt.Errorf("exam index: %s has no title", e.ID)
		}
	}
	return &ix, nil
}

// Parse decodes and validates a task package. Unknown fields, unsafe file
// names and setup commands that are not plain kubectl commands are errors.
func Parse(data []byte) (*Exam, error) {
	if len(data) > MaxPackageBytes {
		return nil, fmt.Errorf("exam package larger than %d bytes", MaxPackageBytes)
	}
	var e Exam
	if err := decodeStrict(data, &e); err != nil {
		return nil, fmt.Errorf("exam package: %w", err)
	}
	if err := e.validate(); err != nil {
		return nil, fmt.Errorf("exam package %q: %w", e.ID, err)
	}
	return &e, nil
}

func (e *Exam) validate() error {
	if e.Format != PackageFormat {
		return fmt.Errorf("unsupported format %q (expected %s): update KubeDrill", e.Format, PackageFormat)
	}
	if !idRe.MatchString(e.ID) || len(e.ID) > 40 {
		return fmt.Errorf("invalid id %q", e.ID)
	}
	if !versionRe.MatchString(e.Version) {
		return fmt.Errorf("invalid version %q", e.Version)
	}
	if e.Target <= 0 || e.Target > 100 {
		return fmt.Errorf("target %d is not between 1 and 100", e.Target)
	}
	if e.ClusterAge != "" {
		if _, err := sim.ParseAge(e.ClusterAge); err != nil {
			return fmt.Errorf("cluster_age: %w", err)
		}
	}
	if strings.TrimSpace(e.World) == "" {
		return errors.New("world is empty")
	}
	if err := e.validateAreas(); err != nil {
		return err
	}
	if len(e.Setup) > MaxSetup {
		return fmt.Errorf("more than %d setup commands", MaxSetup)
	}
	for _, s := range e.Setup {
		if _, err := SetupArgs(s); err != nil {
			return fmt.Errorf("setup: %w", err)
		}
	}
	if len(e.Files) > MaxFiles {
		return fmt.Errorf("more than %d files", MaxFiles)
	}
	for name, text := range e.Files {
		if err := ValidFileName(name); err != nil {
			return err
		}
		if len(text) > MaxFileBytes {
			return fmt.Errorf("file %q is larger than %d bytes", name, MaxFileBytes)
		}
	}
	return e.validateTasks()
}

func (e *Exam) validateAreas() error {
	sum := 0
	seen := map[string]bool{}
	for _, a := range e.Areas {
		if !idRe.MatchString(a.ID) || seen[a.ID] {
			return fmt.Errorf("invalid or duplicate area id %q", a.ID)
		}
		seen[a.ID] = true
		if a.Weight <= 0 {
			return fmt.Errorf("area %s: weight must be positive", a.ID)
		}
		if a.Title.DE == "" || a.Title.EN == "" {
			return fmt.Errorf("area %s: title missing", a.ID)
		}
		sum += a.Weight
	}
	if sum != 100 {
		return fmt.Errorf("area weights add up to %d, not 100", sum)
	}
	return nil
}

func (e *Exam) validateTasks() error {
	if len(e.Tasks) == 0 || len(e.Tasks) > MaxTasks {
		return fmt.Errorf("%d tasks (1 to %d allowed)", len(e.Tasks), MaxTasks)
	}
	seen := map[string]bool{}
	used := map[string]bool{}
	for i := range e.Tasks {
		t := &e.Tasks[i]
		if !idRe.MatchString(t.ID) || seen[t.ID] {
			return fmt.Errorf("invalid or duplicate task id %q", t.ID)
		}
		seen[t.ID] = true
		if e.Area(t.Area) == nil {
			return fmt.Errorf("task %s: unknown area %q", t.ID, t.Area)
		}
		used[t.Area] = true
		if t.Minutes <= 0 || t.Minutes > maxMinutes {
			return fmt.Errorf("task %s: minutes %d out of range", t.ID, t.Minutes)
		}
		if !dnsLabel.MatchString(t.Namespace) {
			return fmt.Errorf("task %s: invalid namespace %q", t.ID, t.Namespace)
		}
		if t.Title.DE == "" || t.Title.EN == "" {
			return fmt.Errorf("task %s: title missing", t.ID)
		}
		if err := validLines(t.Text); err != nil {
			return fmt.Errorf("task %s: text: %w", t.ID, err)
		}
		if err := validLines(t.Hints); err != nil {
			return fmt.Errorf("task %s: hints: %w", t.ID, err)
		}
		if len(t.Checks) == 0 {
			return fmt.Errorf("task %s: no checks", t.ID)
		}
		checks := map[string]bool{}
		onlyKeep := true
		for _, c := range t.Checks {
			if !idRe.MatchString(c.ID) || checks[c.ID] {
				return fmt.Errorf("task %s: invalid or duplicate check id %q", t.ID, c.ID)
			}
			checks[c.ID] = true
			if c.Points <= 0 || c.Points > 100 {
				return fmt.Errorf("task %s, check %s: points %d out of range", t.ID, c.ID, c.Points)
			}
			if c.DE == "" || c.EN == "" {
				return fmt.Errorf("task %s, check %s: description missing", t.ID, c.ID)
			}
			onlyKeep = onlyKeep && c.Keep
		}
		if onlyKeep {
			return fmt.Errorf("task %s: only checks with keep", t.ID)
		}
		if t.Solution != nil {
			for name := range t.Solution.Files {
				if err := ValidFileName(name); err != nil {
					return fmt.Errorf("task %s: solution: %w", t.ID, err)
				}
			}
		}
	}
	if len(used) != len(e.Areas) {
		return errors.New("an area has no task")
	}
	return nil
}

func validLines(l Lines) error {
	if len(l.DE) == 0 || len(l.EN) == 0 {
		return errors.New("no lines")
	}
	if len(l.DE) != len(l.EN) {
		return errors.New("de and en have a different number of lines")
	}
	return nil
}

// ValidFileName accepts only plain relative paths inside the exam directory:
// no absolute paths, no "..", no hidden files, no backslashes.
func ValidFileName(name string) error {
	bad := func(why string) error { return fmt.Errorf("file name %q: %s", name, why) }
	switch {
	case name == "" || len(name) > 200:
		return bad("empty or too long")
	case strings.HasPrefix(name, "/") || strings.HasPrefix(name, "~"):
		return bad("absolute paths are not allowed")
	case strings.ContainsAny(name, "\\\x00:") || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }):
		return bad("contains forbidden characters")
	case path.Clean(name) != name:
		return bad("not a clean relative path")
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." || strings.HasPrefix(seg, ".") {
			return bad("\"..\" and hidden files are not allowed")
		}
	}
	return nil
}
