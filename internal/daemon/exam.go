package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/itdrills/kubedrill/internal/api"
	"github.com/itdrills/kubedrill/internal/exam"
	"github.com/itdrills/kubedrill/internal/inproc"
	"github.com/itdrills/kubedrill/internal/sim"
)

// Keys of the persisted round in the cluster state.
const (
	extraExam       = "exam"
	extraExamBefore = "examBefore"
	extraExamNodes  = "examNodes"        // topology from before the round
	extraHistory    = "challengeHistory" // kept when an exam replaces the cluster
	extraChallenge  = "challenge"
)

// Admin wire types of the practice exams.
type (
	// ExamStartRequest starts a round. The CLI has downloaded and validated
	// the package; the simulator validates the setup commands again.
	ExamStartRequest struct {
		Exam       string    `json:"exam"`
		Version    string    `json:"version"`
		World      string    `json:"world"`
		ClusterAge string    `json:"clusterAge"`
		Setup      []string  `json:"setup"`
		Tasks      []string  `json:"tasks"`
		EndsAt     time.Time `json:"endsAt"`
		Dir        string    `json:"dir"`
	}
	// ExamHintRequest records a revealed hint.
	ExamHintRequest struct {
		Task int `json:"task"`
	}
	// ExamProbeRequest runs read-only kubectl commands for grading.
	ExamProbeRequest struct {
		Commands [][]string `json:"commands"`
		Settle   string     `json:"settle"`
	}
	// ExamProbeResponse has one result per command.
	ExamProbeResponse struct {
		Results []exam.Result `json:"results"`
	}
	// ExamFinishRequest ends a round with its results.
	ExamFinishRequest struct {
		Results []exam.TaskResult `json:"results"`
	}
	// ExamStopRequest ends a round; Restore brings back the cluster from
	// before the round.
	ExamStopRequest struct {
		Restore bool `json:"restore"`
	}
)

type examTopology struct {
	Nodes []sim.NodeSpec `json:"nodes"`
	Bare  bool           `json:"bare"`
}

// ErrNoExam means that no round is running.
var ErrNoExam = errors.New("no practice exam: start one with `kubedrill exam start <id>` (see `kubedrill exam list`)")

// errExamBlocksChallenge refuses a challenge during a round.
var errExamBlocksChallenge = errors.New("a practice exam is running: end it with `kubedrill exam stop` before starting a challenge")

// errExamActive means that a round is already running.
var errExamActive = errors.New("a practice exam is already running: `kubedrill exam submit` grades it, `kubedrill exam stop` ends it")

// examRuntime runs setup and grading commands with kubectl inside the
// simulator process: they never reach the host or another cluster.
type examRuntime struct {
	cluster *sim.Cluster
	dir     string // working directory for kubectl (kubeconfig, cache)

	mu      sync.Mutex // kubectl keeps state in package variables: one run at a time
	kubectl *inproc.Kubectl
}

func (x *examRuntime) round() (*exam.Round, error) {
	raw := x.cluster.GetExtra(extraExam)
	if raw == "" {
		return nil, ErrNoExam
	}
	var r exam.Round
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return nil, fmt.Errorf("corrupt exam state: %w", err)
	}
	return &r, nil
}

func (x *examRuntime) save(r *exam.Round) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	x.cluster.SetExtra(extraExam, string(b))
	return nil
}

// active reports whether a round is running (for the challenge commands).
func (x *examRuntime) active() bool { return x.cluster.GetExtra(extraExam) != "" }

// run executes one kubectl command against the simulated cluster.
func (x *examRuntime) run(args []string, timeout time.Duration) exam.Result {
	if x.kubectl == nil {
		k, err := inproc.New(&api.Server{Cluster: x.cluster})
		if err != nil {
			return exam.Result{Code: 1}
		}
		x.kubectl = k
	}
	// The admin credentials change when the cluster is replaced.
	cfg, err := x.kubectl.Kubeconfig()
	if err != nil {
		return exam.Result{Code: 1}
	}
	kc := filepath.Join(x.dir, "kubeconfig")
	if err := os.MkdirAll(x.dir, 0o700); err != nil {
		return exam.Result{Code: 1}
	}
	if err := WriteFileAtomic(kc, cfg, 0o600); err != nil {
		return exam.Result{Code: 1}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var out, errOut bytes.Buffer
	full := append([]string{"--kubeconfig=" + kc, "--cache-dir=" + filepath.Join(x.dir, "cache")}, args...)
	code := x.kubectl.Run(ctx, inproc.Command{Args: full, Out: &out, Err: &errOut, Terminal: true})
	return exam.Result{Code: code, Stdout: out.String(), Stderr: errOut.String()}
}

func (x *examRuntime) start(req ExamStartRequest) (*exam.Round, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.active() {
		return nil, errExamActive
	}
	if x.cluster.GetExtra(extraChallenge) != "" {
		return nil, errors.New("a challenge is active: end it with `kubedrill challenge stop` before starting a practice exam")
	}
	if len(req.Tasks) == 0 || req.Exam == "" || !req.EndsAt.After(time.Now()) {
		return nil, errors.New("exam start: tasks, exam and end time are required")
	}
	var setup [][]string
	for _, s := range req.Setup {
		args, err := exam.SetupArgs(s)
		if err != nil {
			return nil, err
		}
		setup = append(setup, args)
	}
	opts := sim.SeedOptions{}
	if req.ClusterAge != "" {
		age, err := sim.ParseAge(req.ClusterAge)
		if err != nil {
			return nil, err
		}
		opts.ClusterAge = age
	}
	before, err := x.cluster.Snapshot()
	if err != nil {
		return nil, err
	}
	history := x.cluster.GetExtra(extraHistory)
	beforeJSON, err := json.Marshal(before)
	if err != nil {
		return nil, err
	}
	nodes, bare := x.cluster.Topology()
	topology, err := json.Marshal(examTopology{Nodes: nodes, Bare: bare})
	if err != nil {
		return nil, err
	}
	undo := func() {
		_ = x.cluster.Restore(before)
		x.cluster.SetTopology(nodes, bare)
	}
	if err := x.cluster.Seed([]byte(req.World), opts); err != nil {
		undo()
		return nil, fmt.Errorf("starting world: %w", err)
	}
	pause, _ := sim.ParseAge(exam.SetupPause)
	for _, args := range setup {
		if r := x.run(args, 30*time.Second); r.Code != 0 {
			undo()
			return nil, fmt.Errorf("setup: kubectl %s: %s", strings.Join(args, " "), strings.TrimSpace(r.Stderr))
		}
		x.cluster.Advance(pause)
	}
	r := &exam.Round{Exam: req.Exam, Version: req.Version, Tasks: req.Tasks, StartedAt: time.Now().UTC(),
		EndsAt: req.EndsAt.UTC(), Dir: req.Dir, Hints: make([]int, len(req.Tasks))}
	x.cluster.SetExtra(extraHistory, history)
	x.cluster.SetExtra(extraExamBefore, string(beforeJSON))
	x.cluster.SetExtra(extraExamNodes, string(topology))
	if err := x.save(r); err != nil {
		undo()
		return nil, err
	}
	return r, nil
}

func (x *examRuntime) hint(req ExamHintRequest) (*exam.Round, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	r, err := x.round()
	if err != nil {
		return nil, err
	}
	if req.Task < 0 || req.Task >= len(r.Tasks) {
		return nil, fmt.Errorf("no task %d", req.Task+1)
	}
	if len(r.Hints) != len(r.Tasks) {
		r.Hints = make([]int, len(r.Tasks))
	}
	r.Hints[req.Task]++
	return r, x.save(r)
}

// probeVerbs are the kubectl subcommands the graders use; all of them only
// read (exec runs in a simulated container).
var probeVerbs = map[string]bool{"get": true, "exec": true, "auth": true, "top": true}

// probe runs the commands of the graders after the simulated time has moved
// on by settle; afterwards the cluster is as before (like the website).
func (x *examRuntime) probe(req ExamProbeRequest) (*ExamProbeResponse, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if _, err := x.round(); err != nil {
		return nil, err
	}
	for _, c := range req.Commands {
		if len(c) == 0 || !probeVerbs[c[0]] {
			return nil, fmt.Errorf("exam probe: command %q is not allowed", strings.Join(c, " "))
		}
		for _, a := range c {
			if a == "-f" || strings.HasPrefix(a, "--filename") || strings.HasPrefix(a, "--kubeconfig") || strings.HasPrefix(a, "--context") || strings.HasPrefix(a, "--server") {
				return nil, fmt.Errorf("exam probe: option %q is not allowed", a)
			}
		}
	}
	settle, err := sim.ParseAge(req.Settle)
	if err != nil {
		return nil, err
	}
	snap, err := x.cluster.Snapshot()
	if err != nil {
		return nil, err
	}
	now := x.cluster.Clock.Now()
	defer func() {
		_ = x.cluster.Restore(snap)
		x.cluster.SetTime(now)
	}()
	x.cluster.Advance(settle)
	out := &ExamProbeResponse{Results: make([]exam.Result, 0, len(req.Commands))}
	for _, c := range req.Commands {
		r := x.run(c, 20*time.Second)
		r.Stderr = ""
		out.Results = append(out.Results, r)
	}
	return out, nil
}

func (x *examRuntime) finish(req ExamFinishRequest) (*exam.Round, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	r, err := x.round()
	if err != nil {
		return nil, err
	}
	if r.EndedAt == nil {
		now := time.Now().UTC()
		if now.After(r.EndsAt) {
			now = r.EndsAt
		}
		r.EndedAt = &now
		r.Results = req.Results
	}
	return r, x.save(r)
}

func (x *examRuntime) stop(req ExamStopRequest) (*exam.Round, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	r, err := x.round()
	if err != nil {
		return nil, err
	}
	history := x.cluster.GetExtra(extraHistory)
	if req.Restore {
		var before sim.Snapshot
		if err := json.Unmarshal([]byte(x.cluster.GetExtra(extraExamBefore)), &before); err != nil {
			return nil, fmt.Errorf("the cluster from before the exam cannot be restored: %w (use `kubedrill exam stop --keep`)", err)
		}
		var topo examTopology
		_ = json.Unmarshal([]byte(x.cluster.GetExtra(extraExamNodes)), &topo)
		if err := x.cluster.Restore(&before); err != nil {
			return nil, err
		}
		x.cluster.SetTopology(topo.Nodes, topo.Bare)
		x.cluster.SetExtra(extraHistory, history)
	}
	x.cluster.SetExtra(extraExam, "")
	x.cluster.SetExtra(extraExamBefore, "")
	x.cluster.SetExtra(extraExamNodes, "")
	return r, nil
}

// close releases the loopback listener of kubectl.
func (x *examRuntime) close() {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.kubectl != nil {
		_ = x.kubectl.Close()
		x.kubectl = nil
	}
}
