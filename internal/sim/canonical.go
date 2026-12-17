package sim

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/itdrills/kubedrill/internal/registry"
)

// Canonical is the state of a cluster without everything that differs between
// two runs of the same commands: identifiers, times, status, random names and
// values chosen by the cluster.
type Canonical struct {
	// Objects are keyed by "Kind.group/namespace/name".
	Objects map[string]map[string]any `json:"objects"`
	// Removed lists deleted objects that the cluster itself had created,
	// such as the DaemonSet kube-proxy.
	Removed []string `json:"removed"`
}

const (
	autoValue     = "<auto>"
	restartedAt   = "kubectl.kubernetes.io/restartedAt"
	jobUIDLabel   = "batch.kubernetes.io/controller-uid"
	randomSuffix5 = `-[bcdfghjklmnpqrstvwxz2456789]{5}$`
)

// Kinds that are pure consequences of other objects.
var derivedKinds = map[string]bool{"Event": true, "Endpoints": true, "EndpointSlice": true, "Lease": true, "ComponentStatus": true, "ControllerRevision": true}

// Canonical returns the state for comparison. Objects created by the cluster
// itself (the installation and the pods, replica sets and jobs of
// controllers) are left out unless somebody changed them; all includes them.
func (c *Cluster) Canonical(all bool) Canonical {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := Canonical{Objects: map[string]map[string]any{}, Removed: []string{}}
	same := map[string][]map[string]any{}
	for _, r := range c.Resources() {
		if r.Virtual || r.Storage != nil || derivedKinds[r.Kind] && r.CRD == nil {
			continue
		}
		objs, _ := c.Store.List(r.GVR, "")
		for _, o := range objs {
			m, _ := meta.Accessor(o)
			can := c.canonical(r, o)
			d, derived := c.st.Derived[string(m.GetUID())]
			if derived && !all && d.Hash == canonicalHash(can) {
				continue
			}
			key := objectKey(r, m.GetNamespace(), can["metadata"].(map[string]any)["name"].(string))
			same[key] = append(same[key], can)
		}
	}
	// Objects with the same canonical name are numbered by their content.
	for key, list := range same {
		slices.SortFunc(list, func(a, b map[string]any) int { return strings.Compare(canonicalHash(a), canonicalHash(b)) })
		for i, o := range list {
			k := key
			if i > 0 {
				k = fmt.Sprintf("%s#%d", key, i+1)
			}
			out.Objects[k] = o
		}
	}
	for k := range c.st.Removed {
		out.Removed = append(out.Removed, k)
	}
	slices.Sort(out.Removed)
	return out
}

func objectKey(r *registry.Resource, ns, name string) string {
	k := r.Kind
	if r.GVR.Group != "" {
		k += "." + r.GVR.Group
	}
	if ns != "" {
		k += "/" + ns
	}
	return k + "/" + name
}

func canonicalHash(v map[string]any) string {
	b, _ := json.Marshal(v)
	return fmt.Sprintf("%016x", hash64(string(b)))
}

// markDerived remembers an object created by the cluster itself.
func (c *Cluster) markDerived(r *registry.Resource, o runtime.Object) {
	if derivedKinds[r.Kind] && r.CRD == nil {
		return
	}
	m, _ := meta.Accessor(o)
	if c.st.Derived == nil {
		c.st.Derived = map[string]derived{}
	}
	// The name of a derived object is canonical, so the record comes first.
	c.st.Derived[string(m.GetUID())] = derived{}
	key := objectKey(r, m.GetNamespace(), m.GetName())
	c.st.Derived[string(m.GetUID())] = derived{Hash: canonicalHash(c.canonical(r, o)), Controlled: metav1.GetControllerOf(m) != nil}
	delete(c.st.Removed, key)
}

// baseline declares the current state to be the installation.
func (c *Cluster) baseline() {
	c.st.Derived, c.st.Removed = map[string]derived{}, nil
	// The hashes depend on the names of the owners: first mark all, then hash.
	for range 2 {
		for _, r := range c.Resources() {
			if r.Virtual || r.Storage != nil {
				continue
			}
			objs, _ := c.Store.List(r.GVR, "")
			for _, o := range objs {
				c.markDerived(r, o)
			}
		}
	}
}

// forgetDerived updates the records when an object is deleted.
func (c *Cluster) forgetDerived(r *registry.Resource, m metav1.Object) {
	uid := string(m.GetUID())
	d, ok := c.st.Derived[uid]
	if !ok {
		return
	}
	delete(c.st.Derived, uid)
	if !d.Controlled {
		if c.st.Removed == nil {
			c.st.Removed = map[string]bool{}
		}
		c.st.Removed[objectKey(r, m.GetNamespace(), m.GetName())] = true
	}
}

var (
	debuggerName = regexp.MustCompile(`^(debugger|node-debugger-.*)` + randomSuffix5)
	timeValue    = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d`)
)

// canonical returns the comparable form of one object.
func (c *Cluster) canonical(r *registry.Resource, o runtime.Object) map[string]any {
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
	if err != nil {
		return map[string]any{"metadata": map[string]any{"name": "?"}}
	}
	u = runtime.DeepCopyJSON(normalize(u).(map[string]any))
	m, _ := meta.Accessor(o)
	nested := func(path ...string) map[string]any {
		v, _, _ := unstructured.NestedFieldNoCopy(u, path...)
		x, _ := v.(map[string]any)
		return x
	}
	u["apiVersion"], u["kind"] = r.GVR.GroupVersion().String(), r.Kind
	om := nested("metadata")
	name := m.GetName()
	ctl := metav1.GetControllerOf(m)
	rest := map[string]any{"name": name}
	for _, k := range []string{"namespace", "labels", "annotations", "finalizers"} {
		if v, ok := om[k]; ok {
			rest[k] = v
		}
	}
	if ctl != nil || len(m.GetOwnerReferences()) > 0 {
		var refs []any
		for _, ref := range m.GetOwnerReferences() {
			refs = append(refs, ref.Kind+"/"+c.canonicalName(ref.Kind, m.GetNamespace(), ref.Name))
		}
		rest["ownerReferences"] = refs
	}
	rest["name"] = c.canonicalName(r.Kind, m.GetNamespace(), name)
	u["metadata"] = rest
	labels := nested("metadata", "labels")
	ann := nested("metadata", "annotations")
	for k := range ann {
		switch {
		case k == corev1.LastAppliedConfigAnnotation, strings.HasPrefix(k, "deployment.kubernetes.io/"), k == "deprecated.daemonset.template.generation",
			strings.HasPrefix(k, "pv.kubernetes.io/"), strings.HasPrefix(k, "volume.kubernetes.io/"), strings.HasPrefix(k, "volume.beta.kubernetes.io/"),
			k == "kubernetes.io/service-account.uid":
			delete(ann, k)
		}
	}
	delete(u, "status")
	spec := nested("spec")
	podSpec := spec
	kind := r.Kind
	if r.CRD != nil {
		kind = ""
	}
	switch kind {
	case "Pod":
		if c.isAuto("Pod", m, "nodeName") {
			delete(spec, "nodeName")
		}
		delete(labels, "pod-template-hash")
		delete(labels, "controller-revision-hash")
	case "Deployment", "ReplicaSet", "StatefulSet", "DaemonSet", "Job", "ReplicationController":
		podSpec = nested("spec", "template", "spec")
	case "CronJob":
		podSpec = nested("spec", "jobTemplate", "spec", "template", "spec")
	default:
		podSpec = nil
	}
	if podSpec != nil {
		canonicalPodSpec(podSpec)
	}
	for _, path := range [][]string{{"spec", "template", "metadata", "annotations"}, {"metadata", "annotations"}} {
		if a := nested(path...); a[restartedAt] != nil {
			a[restartedAt] = "<time>"
		}
	}
	dropHash := func(paths ...[]string) {
		for _, p := range paths {
			x := nested(p...)
			for _, k := range []string{"pod-template-hash", jobUIDLabel, "controller-uid"} {
				delete(x, k)
			}
		}
	}
	replicas := func() {
		if n, ok := spec["replicas"].(int64); ok && c.isAuto(kind, m, fmt.Sprintf("replicas=%d", n)) {
			spec["replicas"] = autoValue
		}
	}
	switch kind {
	case "Deployment", "StatefulSet":
		replicas()
	case "ReplicaSet":
		dropHash([]string{"metadata", "labels"}, []string{"spec", "selector", "matchLabels"}, []string{"spec", "template", "metadata", "labels"})
		if ctl != nil {
			delete(spec, "replicas")
			// The controller copies the annotations of the deployment.
			if d, err := c.Store.Get(gvrDeployments, m.GetNamespace(), ctl.Name); err == nil {
				dm, _ := meta.Accessor(d)
				for k, v := range dm.GetAnnotations() {
					if ann[k] == v {
						delete(ann, k)
					}
				}
			}
		} else {
			replicas()
		}
	case "Job":
		dropHash([]string{"metadata", "labels"}, []string{"spec", "selector", "matchLabels"}, []string{"spec", "template", "metadata", "labels"})
	case "Service":
		if c.isAuto(kind, m, "clusterIP") {
			spec["clusterIP"] = autoValue
		}
		delete(spec, "clusterIPs")
		ports, _ := spec["ports"].([]any)
		for _, p := range ports {
			x := p.(map[string]any)
			if c.isAuto(kind, m, fmt.Sprintf("nodePort/%v=%v", x["port"], x["nodePort"])) {
				x["nodePort"] = autoValue
			}
		}
	case "PersistentVolumeClaim":
		if c.isAuto(kind, m, "volumeName") {
			delete(spec, "volumeName")
		}
		rest["finalizers"] = nil
	case "PersistentVolume":
		if c.isAuto(kind, m, "claimRef") {
			delete(spec, "claimRef")
		}
		delete(nested("spec", "claimRef"), "uid")
		delete(nested("spec", "claimRef"), "resourceVersion")
		rest["finalizers"] = nil
	case "Secret":
		if u["type"] == string(corev1.SecretTypeServiceAccountToken) {
			u["data"] = autoValue
		}
	case "CertificateSigningRequest":
		var conds []any
		list, _, _ := unstructured.NestedSlice(mustUnstructured(o), "status", "conditions")
		for _, x := range list {
			conds = append(conds, x.(map[string]any)["type"])
		}
		u["conditions"] = conds
	case "ClusterRole":
		if u["aggregationRule"] != nil {
			delete(u, "rules")
		}
	case "Node":
		taints, _ := spec["taints"].([]any)
		for _, t := range taints {
			delete(t.(map[string]any), "timeAdded")
		}
	case "Namespace":
		delete(u, "spec")
	case "CustomResourceDefinition":
		delete(u, "status")
	}
	out, _ := prune(u).(map[string]any)
	return out
}

func mustUnstructured(o runtime.Object) map[string]any {
	u, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
	return normalize(u).(map[string]any)
}

func canonicalPodSpec(spec map[string]any) {
	for _, k := range []string{"containers", "initContainers", "ephemeralContainers"} {
		list, _ := spec[k].([]any)
		for _, x := range list {
			ct := x.(map[string]any)
			mounts, _ := ct["volumeMounts"].([]any)
			for _, m := range mounts {
				mm := m.(map[string]any)
				if n, _ := mm["name"].(string); strings.HasPrefix(n, tokenVolumePrefix) {
					mm["name"] = tokenVolumePrefix + "*"
				}
			}
			if n, _ := ct["name"].(string); k == "ephemeralContainers" && debuggerName.MatchString(n) {
				ct["name"] = n[:len(n)-5] + "*"
			}
		}
	}
	vols, _ := spec["volumes"].([]any)
	for _, v := range vols {
		vv := v.(map[string]any)
		if n, _ := vv["name"].(string); strings.HasPrefix(n, tokenVolumePrefix) {
			vv["name"] = tokenVolumePrefix + "*"
		}
	}
}

// canonicalName replaces the generated parts of an object's name.
func (c *Cluster) canonicalName(kind, ns, name string) string {
	m := &metav1.ObjectMeta{Namespace: ns, Name: name}
	if i := strings.LastIndex(name, "-"); i > 0 && c.isAuto(kind, m, "name") {
		return name[:i+1] + "*"
	}
	if debuggerName.MatchString(name) {
		return name[:len(name)-5] + "*"
	}
	r := c.resourceOfKind(kind)
	if r == nil {
		return name
	}
	o, err := c.Store.Get(r.GVR, ns, name)
	if err != nil {
		return name
	}
	om, _ := meta.Accessor(o)
	ctl := metav1.GetControllerOf(om)
	if ctl == nil || kind == "Pod" && ctl.Kind == "StatefulSet" || ctl.Kind == "Node" {
		return name
	}
	if _, derived := c.st.Derived[string(om.GetUID())]; !derived {
		return name
	}
	return c.canonicalName(ctl.Kind, ns, ctl.Name) + "-*"
}

// resourceOfKind finds a built-in workload resource by kind.
func (c *Cluster) resourceOfKind(kind string) *registry.Resource {
	switch kind {
	case "Pod", "ReplicaSet", "Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob", "ReplicationController":
		return res(strings.ToLower(kind) + "s")
	}
	return nil
}

// normalize converts typed values so that they can be copied and compared.
func normalize(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		return v
	}
	return fixNumbers(out)
}

// prune removes empty values and creation times.
func prune(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			if k == "creationTimestamp" {
				if s, ok := e.(string); e == nil || ok && timeValue.MatchString(s) {
					continue
				}
			}
			if p := prune(e); p != nil {
				out[k] = p
			} else if m, ok := e.(map[string]any); ok && len(m) == 0 && keepEmpty[k] {
				out[k] = map[string]any{}
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case []any:
		if len(x) == 0 {
			return nil
		}
		out := make([]any, len(x))
		for i := range x {
			if out[i] = prune(x[i]); out[i] == nil {
				out[i] = map[string]any{}
			}
		}
		return out
	}
	return v
}

// keepEmpty are fields for which {} means something else than unset.
var keepEmpty = map[string]bool{"emptyDir": true, "podSelector": true, "namespaceSelector": true, "selector": true}
