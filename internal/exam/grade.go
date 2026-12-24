package exam

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Result is the outcome of one read-only kubectl command run for grading.
type Result struct {
	Code   int    `json:"code"`
	Stdout string `json:"stdout"`
	// Stderr is only used for setup errors; graders never look at it.
	Stderr string `json:"stderr,omitempty"`
}

// Files are the files of the exam directory, by path relative to it.
type Files map[string]string

// Grader decides the check points of one task by rules: it reads the cluster
// with kubectl after the round; how something was created does not matter.
type Grader struct {
	// Commands are read-only kubectl commands (arguments after "kubectl").
	Commands [][]string
	// Reads lists the files of the exam directory the check looks at.
	Reads []string
	// Check gets one result per command and returns check id → fulfilled.
	Check func(out []Result, files Files) map[string]bool
}

// graders holds the graders of all exams by exam id and task id.
var graders = map[string]map[string]Grader{"ckad": ckadGraders, "cka": ckaGraders}

// GraderFor returns the grader of a task.
func GraderFor(examID, taskID string) (Grader, bool) {
	g, ok := graders[examID][taskID]
	return g, ok
}

// Unsupported lists tasks and check ids of an exam package that this version
// of KubeDrill cannot grade ("task" or "task/check"). A non-empty list means:
// update KubeDrill, do not grade.
func Unsupported(e *Exam) []string {
	var out []string
	for _, t := range e.Tasks {
		g, ok := GraderFor(e.ID, t.ID)
		if !ok {
			out = append(out, t.ID)
			continue
		}
		known := g.Check(make([]Result, len(g.Commands)), Files{})
		for _, c := range t.Checks {
			if _, ok := known[c.ID]; !ok {
				out = append(out, t.ID+"/"+c.ID)
			}
		}
	}
	return out
}

// res returns the i-th result or nil (JavaScript: out[i] is undefined).
func res(out []Result, i int) *Result {
	if i < len(out) {
		return &out[i]
	}
	return nil
}

// ---------------------------------------------------------------------------
// Helpers shared by the graders, named like in the original.

func get(ns string, what ...string) []string {
	return append(append([]string{"get"}, what...), "-n", ns, "-o", "json")
}

func items(o V) []V { return o.G("items").Arr() }

// matches: every key of the selector has the same value in the labels.
func matches(selector, labels V) bool {
	for k, v := range selector.Obj() {
		if !strictEq(labels.G(k), v) {
			return false
		}
	}
	return true
}

func labelsOf(m map[string]string) V {
	o := make(map[string]any, len(m))
	for k, v := range m {
		o[k] = v
	}
	return of(o)
}

// selects is a LabelSelector of policies: empty selects everything.
func selects(s V, labels map[string]string) bool {
	l := labelsOf(labels)
	if !matches(s.G("matchLabels"), l) {
		return false
	}
	for _, e := range s.G("matchExpressions").Arr() {
		v, has := labels[e.G("key").String()]
		includes := func() bool {
			for _, x := range e.G("values").Arr() {
				if x.Is(v) {
					return true
				}
			}
			return false
		}
		var ok bool
		switch {
		case e.G("operator").Is("In"):
			ok = has && includes()
		case e.G("operator").Is("NotIn"):
			ok = !has || !includes()
		case e.G("operator").Is("Exists"):
			ok = has
		default:
			ok = !has
		}
		if !ok {
			return false
		}
	}
	return true
}

func alive(p V) bool {
	if p.G("metadata", "deletionTimestamp").Truthy() {
		return false
	}
	phase := p.G("status", "phase")
	return !phase.Is("Succeeded") && !phase.Is("Failed")
}

func ready(p V) bool {
	if !alive(p) {
		return false
	}
	for _, c := range p.G("status", "conditions").Arr() {
		if c.G("type").Is("Ready") && c.G("status").Is("True") {
			return true
		}
	}
	return false
}

var dockerHub = regexp.MustCompile(`^docker\.io/(library/)?`)

// image without the default registry: docker.io/library/nginx = nginx.
func image(name V) string {
	s := ""
	if !name.Nullish() {
		s = name.String()
	}
	return dockerHub.ReplaceAllString(s, "")
}

func containersOf(deploy V) []V { return deploy.G("spec", "template", "spec", "containers").Arr() }

func named(deploy V, name string) V {
	for _, c := range containersOf(deploy) {
		if c.G("name").Is(name) {
			return c
		}
	}
	return undefined
}

// rolledOut: all replicas run the current template and nothing else is left.
func rolledOut(deploy V, replicas float64) bool {
	if !deploy.G("spec", "replicas").IsNum(replicas) {
		return false
	}
	for _, k := range []string{"replicas", "updatedReplicas", "readyReplicas"} {
		if !deploy.G("status", k).IsNum(replicas) {
			return false
		}
	}
	return strictEq(deploy.G("status", "observedGeneration"), deploy.G("metadata", "generation"))
}

// podCount is maxSurge or maxUnavailable as Pods; percentages are rounded
// like the controller does.
func podCount(v V, replicas float64, round func(float64) float64) float64 {
	if n, ok := v.Num(); ok {
		return n
	}
	s := "25%"
	if !v.Nullish() {
		s = v.String()
	}
	return round(parseIntJS(s) * replicas / 100)
}

var quantity = regexp.MustCompile(`^(\d+(?:\.\d+)?)([A-Za-z]*)$`)

var mi = map[string]float64{"Ki": 1.0 / 1024, "Mi": 1, "Gi": 1024, "Ti": 1024 * 1024, "": 1 / (1024.0 * 1024), "k": 1e3 / (1024.0 * 1024), "M": 1e6 / (1024.0 * 1024), "G": 1e9 / (1024.0 * 1024)}

// mebibytes of a memory or storage quantity, NaN if unknown.
func mebibytes(q V) float64 {
	s := ""
	if !q.Nullish() {
		s = q.String()
	}
	m := quantity.FindStringSubmatch(s)
	if m == nil {
		return math.NaN()
	}
	f, ok := mi[m[2]]
	if !ok {
		return math.NaN()
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	return n * f
}

var cpuQuantity = regexp.MustCompile(`^(\d+(?:\.\d+)?)(m?)$`)

// millicores of a CPU quantity, NaN if unknown.
func millicores(q V) float64 {
	s := ""
	if !q.Nullish() {
		s = q.String()
	}
	m := cpuQuantity.FindStringSubmatch(s)
	if m == nil {
		return math.NaN()
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	if m[2] == "" {
		return n * 1000
	}
	return n
}

// target of a path that is written exactly like this in an Ingress.
func target(ingress V, host, path string) string {
	for _, r := range ingress.G("spec", "rules").Arr() {
		if !r.G("host").Is(host) {
			continue
		}
		for _, p := range r.G("http", "paths").Arr() {
			if p.G("path").Is(path) {
				svc := p.G("backend", "service")
				return svc.G("name").String() + ":" + svc.G("port", "number").String()
			}
		}
	}
	return ""
}

type right struct {
	resource string
	verbs    []string
	limited  bool
}

var (
	canIRow  = regexp.MustCompile(`(?m)^(\S+) +\[(.*?)\] +\[(.*?)\] +\[(.*?)\]$`)
	anywayRe = regexp.MustCompile(`^(selfsubject\w+|clustertrustbundles)\.`)
)

// rights are the rows of `kubectl auth can-i --list` about resources.
func rights(r *Result) []right {
	if r == nil || r.Code != 0 {
		return nil
	}
	var out []right
	for _, m := range canIRow.FindAllStringSubmatch(r.Stdout, -1) {
		// what every user and every service account may do anyway
		if anywayRe.MatchString(m[1]) {
			continue
		}
		var verbs []string
		for _, v := range strings.Split(m[4], " ") {
			if v != "" {
				verbs = append(verbs, v)
			}
		}
		out = append(out, right{resource: m[1], verbs: verbs, limited: m[3] != ""})
	}
	return out
}

// cron normalizes a schedule: 03 and 3 are the same hour.
func cron(s V) string {
	str := ""
	if !s.Nullish() {
		str = s.String()
	}
	fields := strings.Fields(str)
	for i, f := range fields {
		fields[i] = stripZeros(f)
	}
	return strings.Join(fields, " ")
}

// stripZeros is f.replace(/^0+(?=\d)/, "").
func stripZeros(f string) string {
	n := 0
	for n < len(f) && f[n] == '0' {
		n++
	}
	switch {
	case n == 0:
		return f
	case n < len(f) && f[n] >= '0' && f[n] <= '9':
		return f[n:]
	case n >= 2:
		return f[n-1:]
	}
	return f
}

// trimSlash is s.replace(/(.)\/$/, "$1"): one trailing slash, not the root.
func trimSlash(s string) string {
	if len(s) >= 2 && strings.HasSuffix(s, "/") {
		return s[:len(s)-1]
	}
	return s
}

// trimJS is String.prototype.trim.
func trimJS(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		return strings.ContainsRune(" \t\n\v\f\r\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff", r)
	})
}

// says: the command succeeded and printed exactly this text.
func says(r *Result, text string) bool { return r != nil && r.Code == 0 && trimJS(r.Stdout) == text }

func succeeded(r *Result) bool { return r != nil && r.Code == 0 }

// failed is r?.code !== 0 (a missing result counts as failed).
func failed(r *Result) bool { return r == nil || r.Code != 0 }

func some(list []V, fn func(V) bool) bool { return slices.ContainsFunc(list, fn) }

func every(list []V, fn func(V) bool) bool {
	for _, x := range list {
		if !fn(x) {
			return false
		}
	}
	return true
}

func filter(list []V, fn func(V) bool) []V {
	var out []V
	for _, x := range list {
		if fn(x) {
			out = append(out, x)
		}
	}
	return out
}
