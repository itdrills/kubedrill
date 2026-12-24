package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/itdrills/kubedrill/internal/exam"
	"github.com/itdrills/kubedrill/internal/sim"
)

// loginWorld is a small starting world like the one of the CKAD task
// "roll-back": a Deployment whose rollout history the setup extends.
const loginWorld = `apiVersion: v1
kind: Namespace
metadata:
  name: login
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: login
  namespace: login
spec:
  replicas: 3
  selector:
    matchLabels: {app: login}
  template:
    metadata:
      labels: {app: login}
    spec:
      containers:
      - name: login
        image: nginx:1.27
`

func newExamRuntime(t *testing.T) *examRuntime {
	t.Helper()
	c := sim.New(sim.Options{Clock: sim.NewFakeClock(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)), Seed: "itdrills"})
	x := &examRuntime{cluster: c, dir: filepath.Join(t.TempDir(), "kubectl")}
	t.Cleanup(x.close)
	return x
}

func startLogin(t *testing.T, x *examRuntime) *exam.Round {
	t.Helper()
	r, err := x.start(ExamStartRequest{Exam: "ckad", Version: "v1", World: loginWorld, ClusterAge: "41d",
		Setup: []string{"kubectl set image deployment/login -n login login=nginx:1.28-slim-v2"},
		Tasks: []string{"roll-back"}, EndsAt: time.Now().Add(7 * time.Minute), Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func gradeRollBack(t *testing.T, x *examRuntime) map[string]bool {
	t.Helper()
	g, _ := exam.GraderFor("ckad", "roll-back")
	p, err := x.probe(ExamProbeRequest{Commands: g.Commands, Settle: exam.Settle})
	if err != nil {
		t.Fatal(err)
	}
	return g.Check(p.Results, nil)
}

func TestExamRoundInTheSimulator(t *testing.T) {
	x := newExamRuntime(t)
	nodesBefore, _ := x.cluster.Topology()
	if _, err := x.round(); err != ErrNoExam {
		t.Fatalf("no round expected, got %v", err)
	}
	r := startLogin(t, x)
	if len(r.Hints) != 1 || r.Exam != "ckad" {
		t.Fatalf("round %+v", r)
	}
	if _, err := x.start(ExamStartRequest{Exam: "ckad", Tasks: []string{"x"}, EndsAt: time.Now().Add(time.Minute)}); err != errExamActive {
		t.Fatalf("second round: %v", err)
	}
	// the setup ran: the broken image is rolled out, nothing is fixed yet
	if got := gradeRollBack(t, x); got["version"] || got["running"] {
		t.Fatalf("nothing done, got %v", got)
	}
	// grading changes nothing
	if out := x.run([]string{"get", "deploy", "login", "-n", "login", "-o", "jsonpath={.spec.template.spec.containers[0].image}"}, 10*time.Second); out.Stdout != "nginx:1.28-slim-v2" {
		t.Fatalf("image after probe: %+v", out)
	}
	// the candidate repairs it (here with the simulator's kubectl)
	if out := x.run([]string{"rollout", "undo", "deploy/login", "-n", "login", "--to-revision=1"}, 10*time.Second); out.Code != 0 {
		t.Fatalf("undo: %+v", out)
	}
	if got := gradeRollBack(t, x); !got["version"] || !got["running"] {
		t.Fatalf("repaired, got %v", got)
	}
	if r, err := x.hint(ExamHintRequest{Task: 0}); err != nil || r.Hints[0] != 1 {
		t.Fatalf("hint: %v %+v", err, r)
	}
	if _, err := x.hint(ExamHintRequest{Task: 3}); err == nil {
		t.Fatal("hint for a missing task accepted")
	}
	done, err := x.finish(ExamFinishRequest{Results: []exam.TaskResult{{Points: 3, Passed: []string{"version", "running"}}}})
	if err != nil || done.EndedAt == nil || done.Results[0].Points != 3 {
		t.Fatalf("finish: %v %+v", err, done)
	}
	// a second finish keeps the first result
	if again, _ := x.finish(ExamFinishRequest{}); again.Results[0].Points != 3 {
		t.Fatalf("finish twice: %+v", again)
	}
	if _, err := x.stop(ExamStopRequest{Restore: true}); err != nil {
		t.Fatal(err)
	}
	if out := x.run([]string{"get", "ns", "login"}, 10*time.Second); out.Code == 0 {
		t.Fatal("the exam namespace survived stop")
	}
	if nodes, _ := x.cluster.Topology(); len(nodes) != len(nodesBefore) || nodes[0].Name != nodesBefore[0].Name {
		t.Fatalf("topology not restored: %+v", nodes)
	}
	if x.active() {
		t.Fatal("round still active")
	}
}

func TestExamStopKeep(t *testing.T) {
	x := newExamRuntime(t)
	startLogin(t, x)
	if _, err := x.stop(ExamStopRequest{Restore: false}); err != nil {
		t.Fatal(err)
	}
	if out := x.run([]string{"get", "ns", "login"}, 10*time.Second); out.Code != 0 {
		t.Fatalf("--keep lost the exam cluster: %+v", out)
	}
}

func TestExamRejectsUnsafeRequests(t *testing.T) {
	x := newExamRuntime(t)
	for _, setup := range []string{"kubectl apply -f /etc/passwd", "sh -c 'id'", "kubectl get pods | sh"} {
		_, err := x.start(ExamStartRequest{Exam: "ckad", World: loginWorld, Setup: []string{setup}, Tasks: []string{"roll-back"}, EndsAt: time.Now().Add(time.Minute)})
		if err == nil {
			t.Errorf("setup %q accepted", setup)
		}
	}
	if x.active() {
		t.Fatal("a rejected start left a round")
	}
	if _, err := x.probe(ExamProbeRequest{Commands: [][]string{{"get", "pods"}}, Settle: "1s"}); err != ErrNoExam {
		t.Fatalf("probe without round: %v", err)
	}
	startLogin(t, x)
	for _, c := range [][]string{{"delete", "ns", "login"}, {"apply", "-f", "/etc/hosts"}, {"get", "pods", "--kubeconfig=/tmp/x"}, {}} {
		if _, err := x.probe(ExamProbeRequest{Commands: [][]string{c}, Settle: "1s"}); err == nil {
			t.Errorf("probe %q accepted", c)
		}
	}
}

func TestExamFailedSetupRestoresTheCluster(t *testing.T) {
	x := newExamRuntime(t)
	_, err := x.start(ExamStartRequest{Exam: "ckad", World: loginWorld, Setup: []string{"kubectl scale deploy missing -n login --replicas=1"},
		Tasks: []string{"roll-back"}, EndsAt: time.Now().Add(time.Minute)})
	if err == nil || !strings.Contains(err.Error(), "setup") {
		t.Fatalf("expected a setup error, got %v", err)
	}
	if x.active() {
		t.Fatal("round left after failed setup")
	}
	if out := x.run([]string{"get", "ns", "login"}, 10*time.Second); out.Code == 0 {
		t.Fatal("the world of a failed start stayed")
	}
}

// TestExamPackagesEndToEnd runs real task packages (in the format of the
// website endpoint) in the simulator: nothing done gives no check point, and
// every sample solution that consists of plain kubectl commands gives all
// points of its task. The packages are not part of this repository:
// KUBEDRILL_EXAM_PACKAGES=<dir with ckad.json and cka.json>.
func TestExamPackagesEndToEnd(t *testing.T) {
	dir := os.Getenv("KUBEDRILL_EXAM_PACKAGES")
	if dir == "" {
		t.Skip("KUBEDRILL_EXAM_PACKAGES not set")
	}
	for _, id := range []string{"ckad", "cka"} {
		t.Run(id, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, id+".json"))
			if err != nil {
				t.Fatal(err)
			}
			e, err := exam.Parse(data)
			if err != nil {
				t.Fatal(err)
			}
			if missing := exam.Unsupported(e); len(missing) > 0 {
				t.Fatalf("unsupported: %v", missing)
			}
			x := newExamRuntime(t)
			var ids []string
			for _, task := range e.Tasks {
				ids = append(ids, task.ID)
			}
			home := t.TempDir()
			t.Chdir(home)
			if _, err := x.start(ExamStartRequest{Exam: e.ID, Version: e.Version, World: e.World, ClusterAge: e.ClusterAge, Setup: e.Setup,
				Tasks: ids, EndsAt: time.Now().Add(time.Hour), Dir: home}); err != nil {
				t.Fatal(err)
			}
			for name, text := range e.Files {
				writeTestFile(t, home, name, text)
			}
			grade := func() map[string]exam.TaskResult {
				out := map[string]exam.TaskResult{}
				for _, task := range e.Tasks {
					g, _ := exam.GraderFor(e.ID, task.ID)
					p, err := x.probe(ExamProbeRequest{Commands: g.Commands, Settle: exam.Settle})
					if err != nil {
						t.Fatal(err)
					}
					files := exam.Files{}
					for _, f := range g.Reads {
						b, _ := os.ReadFile(filepath.Join(home, f))
						files[f] = string(b)
					}
					out[task.ID] = exam.Score(&task, g.Check(p.Results, files))
				}
				return out
			}
			for task, r := range grade() {
				if len(r.Passed) > 0 {
					t.Errorf("%s: nothing done, but %v", task, r.Passed)
				}
			}
			plain := map[string]bool{}
			for _, task := range e.Tasks {
				if task.Solution == nil {
					continue
				}
				for name, text := range task.Solution.Files {
					writeTestFile(t, home, name, text)
				}
				plain[task.ID] = true
				for _, line := range task.Solution.Run {
					args, ok := plainKubectl(line)
					if !ok {
						plain[task.ID] = false
						continue
					}
					if len(args) > 1 && args[0] == "rollout" && args[1] == "status" {
						// waits for real time; the fake clock moves below
						continue
					}
					if out := x.run(args, 30*time.Second); out.Code != 0 {
						t.Errorf("%s: %s: %s", task.ID, line, out.Stderr)
					}
				}
				x.cluster.Advance(10 * time.Second)
			}
			results := grade()
			for _, task := range e.Tasks {
				if plain[task.ID] && results[task.ID].Points != task.Total() {
					t.Errorf("%s: sample solution gives %d of %d (%v)", task.ID, results[task.ID].Points, task.Total(), results[task.ID].Passed)
				}
			}
		})
	}
}

// plainKubectl returns the arguments of a solution line that is a single
// kubectl command without shell features.
func plainKubectl(line string) ([]string, bool) {
	if strings.ContainsAny(line, "|>;&$") {
		return nil, false
	}
	fields := strings.Fields(line)
	if len(fields) < 2 || fields[0] != "kubectl" {
		return nil, false
	}
	var args []string
	for _, f := range fields[1:] {
		args = append(args, strings.Trim(f, `'"`))
	}
	return args, !strings.ContainsAny(line, `'"`)
}

func writeTestFile(t *testing.T, dir, name, text string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}
