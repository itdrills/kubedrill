package sim

import (
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
)

func newTestCluster(t *testing.T) (*Cluster, *FakeClock) {
	t.Helper()
	clk := NewFakeClock(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	return New(Options{Clock: clk, Seed: "test"}), clk
}

func advance(c *Cluster, clk *FakeClock, d time.Duration) {
	for i := time.Duration(0); i < d; i += time.Second {
		clk.Advance(time.Second)
		c.Tick()
	}
}

func deployment(name, image string, replicas int32) *appsv1.Deployment {
	lbl := map[string]string{"app": name}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: lbl},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: lbl},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: lbl},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: name, Image: image}}},
			},
		},
	}
}

func pods(c *Cluster, ns, prefix string) []*corev1.Pod {
	var out []*corev1.Pod
	for _, p := range listTyped[*corev1.Pod](c, gvrPods, ns) {
		if strings.HasPrefix(p.Name, prefix) {
			out = append(out, p)
		}
	}
	return out
}

func getDeploy(t *testing.T, c *Cluster, name string) *appsv1.Deployment {
	o, err := c.Store.Get(gvrDeployments, "default", name)
	if err != nil {
		t.Fatal(err)
	}
	return o.(*appsv1.Deployment)
}

func waitingReason(p *corev1.Pod) string {
	for _, cs := range p.Status.ContainerStatuses {
		if cs.State.Waiting != nil {
			return cs.State.Waiting.Reason
		}
	}
	return ""
}

func TestBootstrap(t *testing.T) {
	c, _ := newTestCluster(t)
	nodes := listTyped[*corev1.Node](c, gvrNodes, "")
	if len(nodes) != 3 {
		t.Fatalf("want 3 nodes, got %d", len(nodes))
	}
	if len(pods(c, "kube-system", "coredns")) != 2 {
		t.Fatalf("coredns pods missing")
	}
}

func TestDeploymentBecomesAvailable(t *testing.T) {
	c, clk := newTestCluster(t)
	if _, err := c.Create(res("deployments"), deployment("nginx", "nginx", 3), false); err != nil {
		t.Fatal(err)
	}
	ps := pods(c, "default", "nginx-")
	if len(ps) != 3 {
		t.Fatalf("want 3 pods, got %d", len(ps))
	}
	advance(c, clk, 10*time.Second)
	d := getDeploy(t, c, "nginx")
	if d.Status.AvailableReplicas != 3 || d.Status.UpdatedReplicas != 3 {
		t.Fatalf("deployment not available: %+v", d.Status)
	}
	for _, p := range pods(c, "default", "nginx-") {
		if p.Status.Phase != corev1.PodRunning || !podReady(p) || p.Spec.NodeName == "" || p.Status.PodIP == "" {
			t.Fatalf("pod not running: %s %+v", p.Name, p.Status)
		}
		if p.Spec.NodeName == "kubedrill-control-plane" {
			t.Fatalf("pod scheduled onto tainted control plane")
		}
	}
}

func TestDeterministicNames(t *testing.T) {
	a, _ := newTestCluster(t)
	b, _ := newTestCluster(t)
	for _, c := range []*Cluster{a, b} {
		if _, err := c.Create(res("deployments"), deployment("web", "nginx:1.27", 2), false); err != nil {
			t.Fatal(err)
		}
	}
	pa, pb := pods(a, "default", "web-"), pods(b, "default", "web-")
	for i := range pa {
		if pa[i].Name != pb[i].Name {
			t.Fatalf("names differ: %s vs %s", pa[i].Name, pb[i].Name)
		}
	}
}

func TestImagePullBackOffAndRollingUpdate(t *testing.T) {
	c, clk := newTestCluster(t)
	_, _ = c.Create(res("deployments"), deployment("web", "nginx:1.27", 2), false)
	advance(c, clk, 10*time.Second)
	_, err := c.Mutate(res("deployments"), "default", "web", "", false, func(o runtime.Object) (runtime.Object, error) {
		d := o.(*appsv1.Deployment)
		d.Spec.Template.Spec.Containers[0].Image = "nginx:1.27-doesnotexist"
		return d, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	advance(c, clk, 30*time.Second)
	var bad, good int
	for _, p := range pods(c, "default", "web-") {
		switch {
		case podReady(p):
			good++
		case waitingReason(p) == "ImagePullBackOff" || waitingReason(p) == "ErrImagePull":
			bad++
		}
	}
	if good != 2 || bad != 1 {
		t.Fatalf("expected 2 old ready pods and 1 broken new pod, got good=%d bad=%d", good, bad)
	}
	// Fix the image: rollout completes and old pods are replaced.
	_, _ = c.Mutate(res("deployments"), "default", "web", "", false, func(o runtime.Object) (runtime.Object, error) {
		d := o.(*appsv1.Deployment)
		d.Spec.Template.Spec.Containers[0].Image = "nginx:1.27.3"
		return d, nil
	})
	advance(c, clk, 30*time.Second)
	d := getDeploy(t, c, "web")
	if d.Status.UpdatedReplicas != 2 || d.Status.AvailableReplicas != 2 || d.Status.Replicas != 2 {
		t.Fatalf("rollout not complete: %+v", d.Status)
	}
	if d.Annotations[revisionAnnotation] != "3" {
		t.Fatalf("want revision 3, got %q", d.Annotations[revisionAnnotation])
	}
}

func TestCrashLoopMissingEnv(t *testing.T) {
	c, clk := newTestCluster(t)
	_, _ = c.Create(res("deployments"), deployment("api", "kubedrill/demo-api:1.4", 1), false)
	advance(c, clk, 40*time.Second)
	p := pods(c, "default", "api-")[0]
	if p.Status.ContainerStatuses[0].RestartCount < 1 {
		t.Fatalf("expected restarts, got %+v", p.Status.ContainerStatuses[0])
	}
	logs, err := c.Logs("default", p.Name, "", true)
	if err != nil || !strings.Contains(strings.Join(logs, "\n"), "DATABASE_URL") {
		t.Fatalf("expected crash logs mentioning DATABASE_URL, got %v %v", logs, err)
	}
}

func TestPendingInsufficientMemory(t *testing.T) {
	c, clk := newTestCluster(t)
	d := deployment("big", "nginx", 1)
	d.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Gi")}
	_, _ = c.Create(res("deployments"), d, false)
	advance(c, clk, 5*time.Second)
	p := pods(c, "default", "big-")[0]
	if p.Spec.NodeName != "" || p.Status.Phase != corev1.PodPending {
		t.Fatalf("pod should be pending")
	}
	if !strings.Contains(p.Status.Conditions[0].Message, "Insufficient memory") {
		t.Fatalf("unexpected message %q", p.Status.Conditions[0].Message)
	}
}

func TestMissingConfigMapRecovers(t *testing.T) {
	c, clk := newTestCluster(t)
	d := deployment("app", "nginx", 1)
	d.Spec.Template.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"}}}}
	_, _ = c.Create(res("deployments"), d, false)
	advance(c, clk, 10*time.Second)
	if r := waitingReason(pods(c, "default", "app-")[0]); r != "CreateContainerConfigError" {
		t.Fatalf("want CreateContainerConfigError, got %q", r)
	}
	_, _ = c.Create(res("configmaps"), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "app-config", Namespace: "default"}, Data: map[string]string{"A": "b"}}, false)
	advance(c, clk, 5*time.Second)
	if !podReady(pods(c, "default", "app-")[0]) {
		t.Fatalf("pod should be ready after creating the configmap")
	}
}

func TestSnapshotRestore(t *testing.T) {
	c, clk := newTestCluster(t)
	snap, err := c.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Create(res("deployments"), deployment("tmp", "nginx", 1), false)
	advance(c, clk, 3*time.Second)
	if err := c.Restore(snap); err != nil {
		t.Fatal(err)
	}
	if len(pods(c, "default", "tmp-")) != 0 {
		t.Fatal("restore did not remove pods")
	}
}

// States saved by v0.1.0 lack pod defaults added since then. Scaling such a
// Deployment must not roll it out again.
func TestNoRolloutForOlderState(t *testing.T) {
	c, clk := newTestCluster(t)
	if _, err := c.Create(res("deployments"), deployment("web", "nginx", 2), false); err != nil {
		t.Fatal(err)
	}
	advance(c, clk, 10*time.Second)
	strip := func(s *corev1.PodSpec) { s.EnableServiceLinks, s.DeprecatedServiceAccount = nil, "" }
	d := getDeploy(t, c, "web")
	strip(&d.Spec.Template.Spec)
	rs := c.ownedReplicaSets(d)[0]
	strip(&rs.Spec.Template.Spec)
	rs.Labels[hashLabel] = podTemplateHash(&d.Spec.Template)
	for gvr, o := range map[schema.GroupVersionResource]runtime.Object{gvrDeployments: d, gvrReplicaSets: rs} {
		if _, err := c.Store.Update(gvr, o); err != nil {
			t.Fatal(err)
		}
	}

	d = getDeploy(t, c, "web")
	d.Spec.Replicas = ptr.To[int32](3)
	if _, err := c.Update(res("deployments"), d, "", false); err != nil {
		t.Fatal(err)
	}
	advance(c, clk, 10*time.Second)
	if list := c.ownedReplicaSets(d); len(list) != 1 || *list[0].Spec.Replicas != 3 {
		t.Fatalf("want the old replica set with 3 replicas, got %d replica sets", len(list))
	}
	d = getDeploy(t, c, "web")
	if d.Status.UpdatedReplicas != 3 {
		t.Fatalf("status does not know the replica set: %+v", d.Status)
	}

	d.Spec.Template.Spec.Containers[0].Image = "nginx:1.28"
	if _, err := c.Update(res("deployments"), d, "", false); err != nil {
		t.Fatal(err)
	}
	if n := len(c.ownedReplicaSets(d)); n != 2 {
		t.Fatalf("a new image needs a new replica set, got %d", n)
	}
}

// A quota that rejects the pods must not be asked again and again.
func TestRejectedPodsBackOff(t *testing.T) {
	c, clk := newTestCluster(t)
	quota := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "q", Namespace: "default"},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceRequestsCPU: resource.MustParse("1")}}}
	if _, err := c.Create(res("resourcequotas"), quota, false); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Create(res("deployments"), deployment("web", "nginx", 2), false); err != nil {
		t.Fatal(err)
	}
	advance(c, clk, 40*time.Minute)
	n := 0
	for _, e := range listTyped[*corev1.Event](c, gvrEvents, "default") {
		if e.Reason == "FailedCreate" {
			n += int(max(e.Count, 1))
		}
	}
	if n < 8 || n > 20 {
		t.Errorf("%d attempts in 40 minutes, want about 12", n)
	}
	// The fix works without waiting for the next attempt.
	if _, err := c.Delete(res("resourcequotas"), "default", "q", metav1.DeletePropagationBackground, false); err != nil {
		t.Fatal(err)
	}
	advance(c, clk, 5*time.Second)
	if got := len(pods(c, "default", "web-")); got != 2 {
		t.Errorf("%d pods after the quota is gone, want 2", got)
	}
}

func TestClusterIPsAreUnique(t *testing.T) {
	c, _ := newTestCluster(t)
	for i := range 12 {
		svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("s%d", i), Namespace: "default"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}}}
		if _, err := c.Create(res("services"), svc, false); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]string{}
	for _, s := range listTyped[*corev1.Service](c, gvrServices, "") {
		if other := seen[s.Spec.ClusterIP]; other != "" {
			t.Errorf("%s and %s share %s", other, s.Name, s.Spec.ClusterIP)
		}
		seen[s.Spec.ClusterIP] = s.Name
	}
}

// Output after a sleep appears at that time, also inside "sh -c", and a
// container that ends by itself restarts while a starting state is built.
func TestLinesAfterSleep(t *testing.T) {
	c, clk := newTestCluster(t)
	if err := c.Seed([]byte(`
apiVersion: v1
kind: Pod
metadata:
  name: load
  annotations: {kubedrill.itdrills.github.io/age: 1h}
spec:
  containers:
  - name: load
    image: busybox:1.37
    command: [sh, -c, "echo begin; sleep 600; echo broken; exit 1"]
`), SeedOptions{}); err != nil {
		t.Fatal(err)
	}
	p := pods(c, "default", "load")[0]
	if n := p.Status.ContainerStatuses[0].RestartCount; n < 4 || n > 6 {
		t.Errorf("%d restarts in an hour, want about 5", n)
	}
	for range 200 {
		advance(c, clk, 10*time.Second)
		p = pods(c, "default", "load")[0]
		if r := p.Status.ContainerStatuses[0].State.Running; r != nil && clk.Now().Sub(r.StartedAt.Time) < time.Minute {
			break
		}
	}
	now, err := c.Logs("default", "load", "", false)
	if err != nil || strings.Join(now, ",") != "begin" {
		t.Errorf("log of the current run: %q %v", now, err)
	}
	before, err := c.Logs("default", "load", "", true)
	if err != nil || strings.Join(before, ",") != "begin,broken" {
		t.Errorf("log of the previous run: %q %v", before, err)
	}
}
