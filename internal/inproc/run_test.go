package inproc

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/itdrills/kubedrill/internal/sim"
)

func TestRecorderReportsWhatWasLookedAt(t *testing.T) {
	setupDir(t)
	c := newCluster(t, shopSeed)
	c.must("logs -n shop pinned --tail=5 -c c")
	last := c.reads[len(c.reads)-1]
	if last.Verb != "get" || last.Resource != "pods" || last.Subresource != "log" || last.Namespace != "shop" || last.Name != "pinned" || last.Query["tailLines"][0] != "5" {
		t.Errorf("logs: %+v", last)
	}
	c.must("get deploy,svc -A -l app=api --field-selector metadata.name!=x")
	if len(c.reads) != 2 || c.reads[0].Group != "apps" || c.reads[1].Resource != "services" || c.reads[0].LabelSelector != "app=api" || c.reads[0].FieldSelector != "metadata.name!=x" {
		t.Errorf("get: %+v", c.reads)
	}
	c.must("exec -n shop pinned -- hostname")
	if last := c.reads[len(c.reads)-1]; last.Subresource != "exec" || last.Verb != "create" || last.Query["command"][0] != "hostname" {
		t.Errorf("exec: %+v", last)
	}
	c.must("run x --image=nginx --dry-run=server")
	if last := c.reads[len(c.reads)-1]; !last.DryRun {
		t.Errorf("dry run: %+v", last)
	}
	c.must("run x --image=nginx --dry-run=client -o yaml")
	if len(c.reads) != 0 {
		t.Errorf("client dry run sent %+v", c.reads)
	}
}

func TestCancelEndsWatches(t *testing.T) {
	setupDir(t)
	c := newCluster(t, shopSeed)
	c.must("get pods")
	for _, line := range []string{"get pods -A -w", "logs -f -n shop deploy/api", "exec -n shop pinned -- sleep 1d", "rollout status deploy/never -n shop"} {
		ctx, cancel := context.WithCancel(context.Background())
		var out lockedBuffer
		done := make(chan int, 1)
		go func() { done <- c.k.Run(ctx, Command{Args: words(line), Out: &out, Err: &out}) }()
		time.Sleep(200 * time.Millisecond)
		cancel()
		select {
		case code := <-done:
			if code != Canceled && !strings.Contains(line, "never") && !strings.Contains(line, "sleep") {
				t.Errorf("%s: exit %d\n%s", line, code, out.String())
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s does not end", line)
		}
		n := len(out.String())
		c.clock.Advance(time.Minute)
		c.sim.Tick()
		if len(out.String()) != n {
			t.Errorf("%s writes after its end", line)
		}
	}
	c.must("get pods")
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(b)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestSnapshotKeepsEverything(t *testing.T) {
	setupDir(t)
	c := newCluster(t, shopSeed)
	c.must("apply -f crd.yaml")
	c.must("create role r --verb=get --resource=pods -n shop")
	c.must("create rolebinding r --role=r --user=jane -n shop")
	before := c.settled()
	snap, err := c.sim.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	c.must("delete crd --all")
	c.must("delete ns shop")
	if c.settled() == before {
		t.Fatal("nothing changed")
	}
	if err := c.sim.Restore(snap); err != nil {
		t.Fatal(err)
	}
	if after := c.settled(); after != before {
		t.Errorf("state differs after restore:\n%s\n--- want\n%s", after, before)
	}
	c.must("auth can-i get pods --as jane -n shop")
	if code, _ := c.run("auth can-i delete pods --as jane -n shop"); code != 1 {
		t.Errorf("exit %d", code)
	}
	c.must("get crd")
}

func TestAdvanceRunsCronJobs(t *testing.T) {
	setupDir(t)
	c := newCluster(t, "")
	c.must("create cronjob tick --image=busybox --schedule='*/5 * * * *' -- date")
	c.sim.Advance(11 * time.Minute)
	if out := c.must("get jobs"); strings.Count(out, "Complete") < 2 {
		t.Errorf("jobs after 11 minutes:\n%s", out)
	}
}

func TestSeedErrors(t *testing.T) {
	for manifest, want := range map[string]string{
		"a: [":                         "invalid YAML",
		"apiVersion: v1\nkind: Nope\n": "Nope",
		"apiVersion: v1\nkind: Pod\nspec: {x: 1}":                                                              "unknown field",
		"apiVersion: v1\nkind: Pod\nmetadata: {name: p, annotations: {kubedrill.itdrills.github.io/age: old}}": "invalid age",
		"apiVersion: v1\nkind: Pod\nmetadata: {name: p}\nspec: {containers: []}":                               "spec.containers: Required value",
	} {
		c := sim.New(sim.Options{Clock: sim.NewFakeClock(time.Unix(1e9, 0))})
		if err := c.Seed([]byte(manifest), sim.SeedOptions{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %v, want %q", manifest, err, want)
		}
	}
	for in, want := range map[string]time.Duration{"3d": 72 * time.Hour, "1d2h": 26 * time.Hour, "90m": 90 * time.Minute, "0s": 0} {
		if got, err := sim.ParseAge(in); err != nil || got != want {
			t.Errorf("ParseAge(%q) = %v, %v", in, got, err)
		}
	}
}

func TestSeedNodesAndCustomResources(t *testing.T) {
	setupDir(t)
	c := newCluster(t, `
apiVersion: v1
kind: Node
metadata: {name: cp, labels: {node-role.kubernetes.io/control-plane: ""}}
---
apiVersion: v1
kind: Node
metadata: {name: gpu, labels: {disk: ssd}}
spec: {taints: [{key: gpu, value: "yes", effect: NoSchedule}], unschedulable: true}
status: {capacity: {cpu: "8", memory: 32Gi}}
---
apiVersion: v1
kind: Node
metadata: {name: plain}
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: backups.ops.example.com}
spec:
  group: ops.example.com
  scope: Namespaced
  names: {plural: backups, singular: backup, kind: Backup}
  versions: [{name: v1, served: true, storage: true, schema: {openAPIV3Schema: {type: object, properties: {spec: {type: object, properties: {schedule: {type: string}}}}}}}]
---
apiVersion: ops.example.com/v1
kind: Backup
metadata: {name: nightly, namespace: ops}
spec: {schedule: daily}
---
apiVersion: v1
kind: Pod
metadata: {name: crash, annotations: {kubedrill.itdrills.github.io/age: 1h}}
spec: {containers: [{name: c, image: busybox, command: ["false"]}]}
`)
	out := c.must("get nodes --show-labels")
	if strings.Count(out, "\n") != 4 || !strings.Contains(out, "disk=ssd") || !strings.Contains(out, "SchedulingDisabled") {
		t.Errorf("nodes:\n%s", out)
	}
	if out := c.must("describe node gpu"); !strings.Contains(out, "gpu=yes:NoSchedule") || !strings.Contains(out, "32Gi") {
		t.Errorf("gpu node:\n%s", out)
	}
	if out := c.must("get backup -n ops nightly -o jsonpath={.spec.schedule}"); out != "daily" {
		t.Errorf("custom resource: %q", out)
	}
	out = c.must("get pod crash -o jsonpath={.status.containerStatuses[0].restartCount}:{.spec.nodeName}")
	n, _ := strconv.Atoi(strings.Split(out, ":")[0])
	if n < 8 || !strings.HasSuffix(out, ":plain") {
		t.Errorf("a pod that crashed for an hour: %s restarts", out)
	}
}

// kubectl checks manifests with types it does not find in OpenAPI v3 against
// v2: removed API versions and lists.
func TestUnknownVersionsAndLists(t *testing.T) {
	dir := setupDir(t)
	c := newCluster(t, "")
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("old.yaml", "apiVersion: networking.k8s.io/v1beta1\nkind: Ingress\nmetadata: {name: old}\nspec: {}\n")
	for _, verb := range []string{"apply", "create"} {
		code, out := c.run(verb + " -f old.yaml")
		if code != 1 || !strings.Contains(out, `no matches for kind "Ingress" in version "networking.k8s.io/v1beta1"`) {
			t.Errorf("%s: %d %s", verb, code, out)
		}
	}
	write("list.yaml", `apiVersion: v1
kind: List
items:
- apiVersion: v1
  kind: ConfigMap
  metadata: {name: a}
- apiVersion: v1
  kind: ConfigMap
  metadata: {name: b}
`)
	c.must("apply -f list.yaml")
	if out := c.must("get cm a b -o name"); out != "configmap/a\nconfigmap/b\n" {
		t.Errorf("list: %s", out)
	}
}
