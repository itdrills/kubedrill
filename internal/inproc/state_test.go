package inproc

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/itdrills/kubedrill/internal/api"
	"github.com/itdrills/kubedrill/internal/sim"
)

const shopSeed = `
apiVersion: v1
kind: Namespace
metadata: {name: shop, annotations: {kubedrill.itdrills.github.io/age: 5d}}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  namespace: shop
  annotations:
    kubedrill.itdrills.github.io/age: 3d
    kubedrill.itdrills.github.io/pod-names: api-7c9d8b6f5-abcde, api-7c9d8b6f5-fghij
spec:
  replicas: 2
  selector: {matchLabels: {app: api}}
  template:
    metadata: {labels: {app: api}}
    spec: {containers: [{name: api, image: "nginx:1.27", resources: {requests: {cpu: 100m}}}]}
---
apiVersion: v1
kind: Pod
metadata: {name: pinned, namespace: shop, annotations: {kubedrill.itdrills.github.io/age: 90m}}
spec:
  nodeName: kubedrill-worker2
  containers: [{name: c, image: "busybox:1.36", command: [sleep, 1d]}]
`

// cluster is a seeded cluster whose clock only moves when the test says so.
type cluster struct {
	t     *testing.T
	sim   *sim.Cluster
	clock *sim.FakeClock
	k     *Kubectl
	reads []api.Access
}

func newCluster(t *testing.T, seed string) *cluster {
	t.Helper()
	clock := sim.NewFakeClock(time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC))
	c := &cluster{t: t, clock: clock, sim: sim.New(sim.Options{Clock: clock})}
	if err := c.sim.Seed([]byte(seed), sim.SeedOptions{}); err != nil {
		t.Fatal(err)
	}
	var err error
	if c.k, err = New(&api.Server{Cluster: c.sim}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.k.Close() })
	return c
}

// run executes one command line; the simulated time runs fast meanwhile.
func (c *cluster) run(line string) (int, string) {
	c.t.Helper()
	cfg, err := c.k.Kubeconfig()
	if err != nil {
		c.t.Fatal(err)
	}
	if _, err := os.Stat(os.Getenv("KUBECONFIG")); err != nil {
		if err := os.WriteFile(os.Getenv("KUBECONFIG"), cfg, 0o600); err != nil {
			c.t.Fatal(err)
		}
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
				c.clock.Advance(time.Second)
				c.sim.Tick()
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var out bytes.Buffer
	c.reads = nil
	code := c.k.Run(ctx, Command{Args: words(line), Out: &out, Err: &out, Record: func(a api.Access) { c.reads = append(c.reads, a) }})
	close(stop)
	<-done
	return code, out.String()
}

func (c *cluster) must(line string) string {
	c.t.Helper()
	code, out := c.run(line)
	if code != 0 {
		c.t.Fatalf("kubectl %s: exit %d\n%s", line, code, out)
	}
	return out
}

// settled lets the controllers finish and returns the canonical state.
func (c *cluster) settled() string {
	for range 60 {
		c.clock.Advance(time.Second)
		c.sim.Tick()
	}
	b, err := json.MarshalIndent(c.sim.Canonical(false), "", " ")
	if err != nil {
		c.t.Fatal(err)
	}
	return string(b)
}

func TestSeedHistory(t *testing.T) {
	setupDir(t)
	c := newCluster(t, shopSeed)
	out := c.must("get pods -n shop -o wide")
	for _, want := range []string{"api-7c9d8b6f5-abcde", "api-7c9d8b6f5-fghij", "3d", "90m", "kubedrill-worker2"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing in\n%s", want, out)
		}
	}
	if strings.Count(out, "Running") != 3 {
		t.Errorf("not all pods run:\n%s", out)
	}
	if out := c.must("get deploy -n shop -o yaml"); strings.Contains(out, "kubedrill.itdrills.github.io") {
		t.Errorf("seed annotations are visible:\n%s", out)
	}
	if out := c.must("get nodes"); !strings.Contains(out, "12d") {
		t.Errorf("nodes have no age:\n%s", out)
	}
}

// TestStateComparison runs the reference and the learner's way on two
// clusters that differ in age and random names, and compares the states.
func TestStateComparison(t *testing.T) {
	setupDir(t)
	for name, tc := range map[string]struct {
		a, b []string
		same bool
	}{
		"run": {[]string{"run web --image=nginx:1.27 --port=80"}, []string{"apply -f pod-run.yaml"}, true},
		"deployment imperative or not": {
			[]string{"create deployment web --image=nginx:1.27 --replicas=3"},
			[]string{"create deploy web --image nginx:1.27", "scale deploy/web --replicas 3"}, true},
		"other replicas":  {[]string{"create deployment web --image=nginx:1.27 --replicas=3"}, []string{"create deployment web --image=nginx:1.27 --replicas=2"}, false},
		"other namespace": {[]string{"run web --image=nginx -n shop"}, []string{"run web --image=nginx"}, false},
		"expose": {[]string{"expose deploy api -n shop --port=80 --type=NodePort"},
			[]string{"-n shop create service nodeport api --tcp=80", "-n shop delete svc api", "expose -n shop deployment/api --type NodePort --port 80"}, true},
		"fixed node port":    {[]string{"-n shop create svc nodeport x --tcp=80 --node-port=30080"}, []string{"-n shop create svc nodeport x --tcp=80"}, false},
		"restart":            {[]string{"rollout restart deploy/api -n shop"}, []string{"-n shop rollout restart deployment api"}, true},
		"no restart":         {[]string{"rollout restart deploy/api -n shop"}, nil, false},
		"delete pod":         {[]string{"delete pod -n shop pinned"}, []string{"-n shop delete po/pinned --force --grace-period 0"}, true},
		"pod of a workload":  {[]string{"delete pod -n shop api-7c9d8b6f5-abcde"}, nil, true},
		"system object":      {[]string{"delete ds kube-proxy -n kube-system"}, nil, false},
		"cordon":             {[]string{"cordon kubedrill-worker"}, []string{`patch node kubedrill-worker -p '{"spec":{"unschedulable":true}}'`}, true},
		"cordon other":       {[]string{"cordon kubedrill-worker"}, []string{"cordon kubedrill-worker2"}, false},
		"taint":              {[]string{"taint node kubedrill-worker a=b:NoSchedule"}, nil, false},
		"label":              {[]string{"label pod pinned -n shop tier=x"}, []string{"label pod pinned -n shop tier=y", "label pod pinned -n shop tier=x --overwrite"}, true},
		"label workload pod": {[]string{"label pod api-7c9d8b6f5-abcde -n shop tier=x"}, nil, false},
		"job":                {[]string{"create job j --image=busybox -- echo hi"}, []string{"create job j --image busybox -- echo hi"}, true},
		"job from cronjob":   {[]string{"create cronjob c --image=busybox --schedule=@yearly -- date", "create job j --from=cronjob/c"}, []string{"create cj c --image=busybox --schedule @yearly -- date", "create job j --from cj/c"}, true},
		"rbac": {[]string{"create role r --verb=get,list --resource=pods -n shop", "create rolebinding rb --role=r --user=jane -n shop"},
			[]string{"-n shop create role r --verb=get --verb=list --resource=pods", "-n shop create rolebinding rb --role r --user jane"}, true},
		"secret value": {[]string{"create secret generic s --from-literal=a=b"}, []string{"create secret generic s --from-literal=a=c"}, false},
		"debug":        {[]string{"debug pinned -n shop --image=busybox -- true"}, []string{"-n shop debug pinned --image busybox -- true"}, true},
		"hpa":          {[]string{"autoscale deploy api -n shop --min=3 --max=5"}, []string{"-n shop autoscale deployment api --max=5 --min=3"}, true},
		"read only":    {[]string{"get pods -A", "describe pod -n shop pinned"}, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			_ = os.WriteFile("pod-run.yaml", []byte("apiVersion: v1\nkind: Pod\nmetadata: {name: web, labels: {run: web}}\nspec: {containers: [{name: web, image: 'nginx:1.27', ports: [{containerPort: 80}]}]}\n"), 0o600)
			states := [2]string{}
			for i, lines := range [][]string{tc.a, tc.b} {
				_ = os.Remove(os.Getenv("KUBECONFIG"))
				c := newCluster(t, shopSeed)
				for range i * 3 {
					c.clock.Advance(7 * time.Second)
					c.sim.Tick()
				}
				for _, l := range lines {
					c.must(l)
				}
				states[i] = c.settled()
			}
			if (states[0] == states[1]) != tc.same {
				t.Errorf("same = %v, want %v\n--- a\n%s\n--- b\n%s", !tc.same, tc.same, states[0], states[1])
			}
		})
	}
}

func TestUntouchedClusterHasOnlySeededObjects(t *testing.T) {
	setupDir(t)
	var st sim.Canonical
	if err := json.Unmarshal([]byte(newCluster(t, shopSeed).settled()), &st); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"Namespace/shop", "Deployment.apps/shop/api", "Pod/shop/pinned"} {
		if st.Objects[k] == nil {
			t.Errorf("%s is missing", k)
		}
		delete(st.Objects, k)
	}
	for k, o := range st.Objects {
		t.Errorf("unexpected %s: %v", k, o)
	}
	if len(st.Removed) > 0 {
		t.Errorf("removed: %v", st.Removed)
	}
}
