package sim

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/yaml"

	"github.com/itdrills/kubedrill/internal/registry"
)

// Annotations that control seeding. They are removed from the objects.
const (
	// AgeAnnotation is the age of an object, e.g. "3d" or "90m".
	AgeAnnotation = annotationPrefix + "age"
	// PodNamesAnnotation fixes the names of the pods a workload creates,
	// separated by commas.
	PodNamesAnnotation = annotationPrefix + "pod-names"
)

// SeedOptions describe the starting state of a cluster.
type SeedOptions struct {
	// ClusterAge is the age of the cluster itself; default 12 days.
	ClusterAge time.Duration
	// DefaultAge is the age of objects without an age annotation.
	DefaultAge time.Duration
	// Nodes is the topology if the manifests contain no nodes.
	Nodes []NodeSpec
	// Bare leaves out the ingress controller.
	Bare bool
}

const defaultClusterAge = 12 * 24 * time.Hour

type seedObject struct {
	r     *registry.Resource
	obj   runtime.Object
	age   time.Duration
	names []string
}

// ParseAge parses a duration with the additional unit d for days.
func ParseAge(s string) (time.Duration, error) {
	total := time.Duration(0)
	if d, rest, ok := strings.Cut(s, "d"); ok {
		var n int
		if _, err := fmt.Sscanf(d, "%d", &n); err != nil {
			return 0, fmt.Errorf("invalid age %q", s)
		}
		total, s = time.Duration(n)*24*time.Hour, rest
		if s == "" {
			return total, nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid age %q", s)
	}
	return total + d, nil
}

// Seed replaces the cluster by a new one that contains the objects of a
// multi-document manifest. The objects are created in the past, so that their
// controllers, pods and events have a history when Seed returns.
func (c *Cluster) Seed(manifest []byte, o SeedOptions) error {
	if o.ClusterAge <= 0 {
		o.ClusterAge = defaultClusterAge
	}
	objs, nodes, err := parseSeed(manifest, o)
	if err != nil {
		return err
	}
	spec := o.Nodes
	if len(nodes) > 0 {
		spec = nil
		for i, n := range nodes {
			spec = append(spec, nodeSpecOf(n, i))
		}
	}
	for _, x := range objs {
		o.ClusterAge = max(o.ClusterAge, x.age+time.Minute)
	}
	now := c.Clock.Now()
	at := now.Add(-o.ClusterAge)
	clock := NewFakeClock(at)
	fresh := New(Options{Clock: clock, Seed: c.seed, Nodes: spec, Bare: o.Bare})
	if err := fresh.replay(clock, now, objs, nodes); err != nil {
		return err
	}
	snap, err := fresh.Snapshot()
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.opts.Nodes, c.opts.Bare = fresh.opts.Nodes, o.Bare
	return c.restore(snap)
}

func parseSeed(manifest []byte, o SeedOptions) ([]seedObject, []*corev1.Node, error) {
	var objs []seedObject
	var nodes []*corev1.Node
	// Custom resources of CRDs in the same manifest can be used right away.
	var custom []*registry.Resource
	var add func(doc []byte) error
	add = func(doc []byte) error {
		j, err := yaml.YAMLToJSON(doc)
		if err != nil {
			return fmt.Errorf("invalid YAML: %w", err)
		}
		u := &unstructured.Unstructured{}
		if err := json.Unmarshal(j, &u.Object); err != nil {
			return fmt.Errorf("invalid manifest: %w", err)
		}
		if items, ok := u.Object["items"].([]any); ok && strings.HasSuffix(u.GetKind(), "List") {
			for _, it := range items {
				b, err := json.Marshal(it)
				if err != nil {
					return err
				}
				if err := add(b); err != nil {
					return err
				}
			}
			return nil
		}
		x := seedObject{age: o.DefaultAge}
		ann := u.GetAnnotations()
		if a, ok := ann[AgeAnnotation]; ok {
			if x.age, err = ParseAge(a); err != nil {
				return fmt.Errorf("%s %s: %w", u.GetKind(), u.GetName(), err)
			}
		}
		if n, ok := ann[PodNamesAnnotation]; ok {
			for _, s := range strings.Split(n, ",") {
				x.names = append(x.names, strings.TrimSpace(s))
			}
		}
		maps.DeleteFunc(ann, func(k, _ string) bool { return strings.HasPrefix(k, annotationPrefix) })
		if len(ann) == 0 {
			unstructured.RemoveNestedField(u.Object, "metadata", "annotations")
		} else {
			u.SetAnnotations(ann)
		}
		gvk := u.GroupVersionKind()
		for _, r := range custom {
			if r.GVK() == gvk {
				if bad := PruneUnknown(r, u.Object); len(bad) > 0 {
					return fmt.Errorf("%s %s: unknown field %q", u.GetKind(), u.GetName(), bad[0])
				}
				x.r, x.obj = r.Stored(), u
				if r.ToStorage != nil {
					x.obj = r.ToStorage(u)
				}
				objs = append(objs, x)
				return nil
			}
		}
		b, err := json.Marshal(u.Object)
		if err != nil {
			return err
		}
		if x.r, x.obj, err = registry.Decode(b); err != nil {
			return err
		}
		switch t := x.obj.(type) {
		case *corev1.Node:
			nodes = append(nodes, t)
			return nil
		default:
			if crd := asCRD(t); crd != nil {
				custom = append(custom, registry.FromCRD(crd)...)
			}
		}
		objs = append(objs, x)
		return nil
	}
	for i, doc := range registry.SplitYAML(manifest) {
		if err := add(doc); err != nil {
			return nil, nil, fmt.Errorf("document %d: %w", i+1, err)
		}
	}
	sort.SliceStable(objs, func(i, j int) bool { return objs[i].age > objs[j].age })
	return objs, nodes, nil
}

func nodeSpecOf(n *corev1.Node, i int) NodeSpec {
	s := NodeSpec{Name: n.Name, CPU: "2", Memory: "4Gi", IP: fmt.Sprintf("172.18.0.%d", i+2)}
	if _, ok := n.Labels["node-role.kubernetes.io/control-plane"]; ok {
		s.ControlPlane, s.CPU, s.Memory = true, "4", "8Gi"
	}
	if q, ok := n.Status.Capacity[corev1.ResourceCPU]; ok {
		s.CPU = q.String()
	}
	if q, ok := n.Status.Capacity[corev1.ResourceMemory]; ok {
		s.Memory = q.String()
	}
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			s.IP = a.Address
		}
	}
	return s
}

// replay creates the objects at their time and lets the controllers work.
func (c *Cluster) replay(clock *FakeClock, now time.Time, objs []seedObject, nodes []*corev1.Node) error {
	c.settle(clock, now, 90)
	c.mu.Lock()
	for _, n := range nodes {
		o, err := c.Store.Get(gvrNodes, "", n.Name)
		if err != nil {
			c.mu.Unlock()
			return err
		}
		cur := o.(*corev1.Node)
		maps.Copy(cur.Labels, n.Labels)
		for k, v := range n.Annotations {
			cur.Annotations[k] = v
		}
		cur.Spec.Unschedulable = n.Spec.Unschedulable
		if n.Spec.Taints != nil {
			cur.Spec.Taints = n.Spec.Taints
		}
		if len(n.Status.Conditions) > 0 {
			cur.Status.Conditions = n.Status.Conditions
		}
		if _, err := c.Store.Update(gvrNodes, cur); err != nil {
			c.mu.Unlock()
			return err
		}
	}
	c.mu.Unlock()
	for i := 0; i < len(objs); {
		at := now.Add(-objs[i].age)
		if cur := clock.Now(); at.After(cur) {
			clock.Advance(at.Sub(cur))
			c.Tick()
		}
		j := i
		for ; j < len(objs) && objs[j].age == objs[i].age; j++ {
			if err := c.seedOne(objs[j]); err != nil {
				m, _ := meta.Accessor(objs[j].obj)
				return fmt.Errorf("%s %s: %w", objs[j].r.Kind, m.GetName(), err)
			}
		}
		next := now
		if j < len(objs) {
			next = now.Add(-objs[j].age)
		}
		c.settle(clock, next, 250)
		i = j
	}
	if d := now.Sub(clock.Now()); d > 0 {
		clock.Advance(d)
	}
	c.Tick()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.st.PodNames = nil
	return nil
}

func (c *Cluster) seedOne(x seedObject) error {
	m, err := meta.Accessor(x.obj)
	if err != nil {
		return err
	}
	if x.r.Namespaced {
		ns := m.GetNamespace()
		if ns == "" {
			ns = "default"
			m.SetNamespace(ns)
		}
		if _, err := c.Store.Get(gvrNamespaces, "", ns); err != nil {
			if _, err := c.Create(res("namespaces"), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, false); err != nil {
				return err
			}
		}
	}
	if len(x.names) > 0 {
		c.mu.Lock()
		if c.st.PodNames == nil {
			c.st.PodNames = map[string][]string{}
		}
		c.st.PodNames[x.r.Kind+"/"+m.GetNamespace()+"/"+m.GetName()] = slices.Clone(x.names)
		c.mu.Unlock()
	}
	if _, err := c.Store.Get(x.r.GVR, m.GetNamespace(), m.GetName()); err == nil {
		// Namespaces, default service accounts and the like exist already.
		_, err := c.Update(x.r, x.obj, "", false)
		return err
	}
	_, err = c.Create(x.r, x.obj, false)
	return err
}

// settle advances the clock until nothing changes any more. Containers that
// keep failing are followed from one restart to the next, at most budget steps.
func (c *Cluster) settle(clock *FakeClock, until time.Time, budget int) {
	quiet := 0
	for range budget {
		next := clock.Now().Add(time.Second)
		if quiet >= 12 {
			if next = c.nextWake(clock.Now()); next.IsZero() {
				return
			}
			quiet = 8
		}
		if next.After(until) {
			return
		}
		before := c.Store.ResourceVersion()
		clock.Advance(next.Sub(clock.Now()))
		c.Tick()
		if c.Store.ResourceVersion() == before {
			quiet++
		} else {
			quiet = 0
		}
	}
}

// nextWake is the next time at which a container or controller does something.
func (c *Cluster) nextWake(now time.Time) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	var next time.Time
	for _, rt := range c.st.Pods {
		for _, ct := range rt.Containers {
			at := ct.NextAt
			if ct.Phase == cRunning && !ct.Plan.LongRunning {
				at = ct.StartedAt.Add(ct.Plan.RunFor)
			}
			if at.After(now) && (next.IsZero() || at.Before(next)) {
				next = at
			}
		}
	}
	for _, b := range c.st.Blocked {
		if at := b.retryAt(); at.After(now) && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	return next
}
