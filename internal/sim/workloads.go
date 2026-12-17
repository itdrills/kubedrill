package sim

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

var (
	gvrStatefulSets = appsv1.SchemeGroupVersion.WithResource("statefulsets")
	gvrDaemonSets   = appsv1.SchemeGroupVersion.WithResource("daemonsets")
	gvrRevisions    = appsv1.SchemeGroupVersion.WithResource("controllerrevisions")
	gvrJobs         = batchv1.SchemeGroupVersion.WithResource("jobs")
	gvrCronJobs     = batchv1.SchemeGroupVersion.WithResource("cronjobs")
)

const (
	revisionHashLabel = appsv1.ControllerRevisionHashLabelKey
	podNameLabel      = appsv1.StatefulSetPodNameLabel
)

// podName returns the next name for a pod of a workload: a fixed one if the
// cluster was seeded with names, else prefix plus a random suffix.
func (c *Cluster) podName(kind, ns, workload, prefix string) string {
	k := kind + "/" + ns + "/" + workload
	if names := c.st.PodNames[k]; len(names) > 0 {
		c.st.PodNames[k] = names[1:]
		return names[0]
	}
	return prefix + c.suffix(5)
}

// blocked is an owner whose pods were rejected, for example by a quota.
type blocked struct {
	Since time.Time `json:"since"`
	Last  time.Time `json:"last"`
	Cause string    `json:"cause"`
}

// maxCreateDelay is the longest pause of the controllers' work queue.
const maxCreateDelay = 1000 * time.Second

func (b *blocked) retryAt() time.Time {
	return b.Last.Add(min(max(b.Last.Sub(b.Since), time.Second), maxCreateDelay))
}

// blockers changes whenever another attempt may have a different result. A
// real controller would wait for its next try; here the fix works at once.
func (c *Cluster) blockers(owner metav1.Object) string {
	ns := owner.GetNamespace()
	s := strconv.FormatInt(owner.GetGeneration(), 10)
	if o, err := c.Store.Get(gvrNamespaces, "", ns); err == nil {
		s += "/" + o.(*corev1.Namespace).ResourceVersion
	}
	for _, q := range listTyped[*corev1.ResourceQuota](c, gvrQuotas, ns) {
		s += "/" + q.ResourceVersion
	}
	for _, l := range listTyped[*corev1.LimitRange](c, gvrLimitRanges, ns) {
		s += "/" + l.ResourceVersion
	}
	for _, a := range listTyped[*corev1.ServiceAccount](c, gvrSAs, ns) {
		s += "/" + a.Name
	}
	return s
}

// mayCreate tells whether it is time to try again after a rejected pod. The
// pause doubles with every attempt.
func (c *Cluster) mayCreate(owner metav1.Object) bool {
	b := c.st.Blocked[string(owner.GetUID())]
	return b == nil || !c.Clock.Now().Before(b.retryAt()) || b.Cause != c.blockers(owner)
}

func (c *Cluster) createResult(owner metav1.Object, err error) {
	uid := string(owner.GetUID())
	if err == nil {
		delete(c.st.Blocked, uid)
		return
	}
	now, cause := c.Clock.Now(), c.blockers(owner)
	if c.st.Blocked == nil {
		c.st.Blocked = map[string]*blocked{}
	}
	if b := c.st.Blocked[uid]; b != nil && b.Cause == cause {
		b.Last = now
		return
	}
	c.st.Blocked[uid] = &blocked{Since: now, Last: now, Cause: cause}
}

// newPod creates a pod from a template. Failures are reported as events like
// the real controllers do.
func (c *Cluster) newPod(owner metav1.Object, kind, component, name string, tmpl *corev1.PodTemplateSpec, mod func(*corev1.Pod)) (*corev1.Pod, error) {
	if !c.mayCreate(owner) {
		return nil, errors.New("waiting for the next attempt")
	}
	t := tmpl.DeepCopy()
	ref := controllerRef(kind, owner.GetName(), string(owner.GetUID()))
	if kind == "Job" {
		ref.APIVersion = "batch/v1"
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: owner.GetNamespace(), Labels: t.Labels, Annotations: t.Annotations, Finalizers: t.Finalizers,
		OwnerReferences: []metav1.OwnerReference{ref}}, Spec: t.Spec}
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	if mod != nil {
		mod(pod)
	}
	obj := owner.(runtime.Object)
	_, err := c.create(res("pods"), pod, false)
	c.createResult(owner, err)
	if err != nil {
		msg := "Error creating: " + err.Error()
		if kind == "StatefulSet" {
			msg = fmt.Sprintf("create Pod %s in StatefulSet %s failed error: %s", name, owner.GetName(), err)
		}
		c.recordEvent(obj, kind, corev1.EventTypeWarning, "FailedCreate", msg, component, "")
		return nil, err
	}
	msg := "Created pod: " + pod.Name
	if kind == "StatefulSet" {
		msg = fmt.Sprintf("create Pod %s in StatefulSet %s successful", name, owner.GetName())
	}
	c.recordEvent(obj, kind, corev1.EventTypeNormal, "SuccessfulCreate", msg, component, "")
	return pod, nil
}

// ---------------------------------------------------------------------------
// Revisions of StatefulSets and DaemonSets (kubectl rollout history/undo)

// templatePatch is the payload of a ControllerRevision. kubectl compares it
// byte by byte, so it is built exactly like upstream's getPatch.
func templatePatch(workload runtime.Object) []byte {
	b, _ := json.Marshal(workload)
	var raw map[string]any
	_ = json.Unmarshal(b, &raw)
	spec, _ := raw["spec"].(map[string]any)
	template, _ := spec["template"].(map[string]any)
	template["$patch"] = "replace"
	out, _ := json.Marshal(map[string]any{"spec": map[string]any{"template": template}})
	return out
}

// syncRevisions ensures a ControllerRevision for the current template and
// returns all revisions, oldest first, and the current one.
func (c *Cluster) syncRevisions(owner metav1.Object, kind string, tmpl *corev1.PodTemplateSpec, limit int32) ([]*appsv1.ControllerRevision, *appsv1.ControllerRevision) {
	var revs []*appsv1.ControllerRevision
	for _, r := range listTyped[*appsv1.ControllerRevision](c, gvrRevisions, owner.GetNamespace()) {
		if isControlledBy(r, owner.GetUID()) {
			revs = append(revs, r)
		}
	}
	sort.Slice(revs, func(i, j int) bool { return revs[i].Revision < revs[j].Revision })
	var last int64
	if n := len(revs); n > 0 {
		last = revs[n-1].Revision
	}
	data := templatePatch(owner.(runtime.Object))
	hash := templateHash(data)
	for i, r := range revs {
		if r.Labels[revisionHashLabel] != hash {
			continue
		}
		if r.Revision < last { // rollback: the old template becomes the newest revision
			r.Revision = last + 1
			_, _ = c.Store.Update(gvrRevisions, r)
			revs = append(append(revs[:i:i], revs[i+1:]...), r)
		}
		return revs, r
	}
	labels := maps.Clone(tmpl.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels[revisionHashLabel] = hash
	var anno map[string]string
	if cause := owner.GetAnnotations()["kubernetes.io/change-cause"]; cause != "" {
		anno = map[string]string{"kubernetes.io/change-cause": cause}
	}
	cur := &appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: owner.GetName() + "-" + hash, Namespace: owner.GetNamespace(), Labels: labels, Annotations: anno,
		OwnerReferences: []metav1.OwnerReference{controllerRef(kind, owner.GetName(), string(owner.GetUID()))}},
		Data: runtime.RawExtension{Raw: data}, Revision: last + 1}
	if _, err := c.create(res("controllerrevisions"), cur, false); err != nil {
		return revs, cur
	}
	revs = append(revs, cur)
	for len(revs) > int(limit)+1 {
		_ = c.delete(res("controllerrevisions"), revs[0], metav1.DeletePropagationBackground)
		revs = revs[1:]
	}
	return revs, cur
}

// ---------------------------------------------------------------------------
// StatefulSets

func (c *Cluster) syncStatefulSets() {
	for _, s := range listTyped[*appsv1.StatefulSet](c, gvrStatefulSets, "") {
		c.syncStatefulSet(s)
	}
}

func ordinalOf(pod, set string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(pod, set+"-"))
	if err != nil {
		return -1
	}
	return n
}

func (c *Cluster) syncStatefulSet(s *appsv1.StatefulSet) {
	revs, cur := c.syncRevisions(s, "StatefulSet", &s.Spec.Template, ptr.Deref(s.Spec.RevisionHistoryLimit, 10))
	start := 0
	if s.Spec.Ordinals != nil {
		start = int(s.Spec.Ordinals.Start)
	}
	want := int(*s.Spec.Replicas)
	pods := map[int]*corev1.Pod{}
	for _, p := range c.ownedPods(string(s.UID), s.Namespace) {
		pods[ordinalOf(p.Name, s.Name)] = p
	}
	parallel := s.Spec.PodManagementPolicy == appsv1.ParallelPodManagement
	oldRev := s.Status.CurrentRevision
	partition := 0
	if ru := s.Spec.UpdateStrategy.RollingUpdate; ru != nil {
		partition = int(ptr.Deref(ru.Partition, 0))
	}
	blocked := false
	for i := start; i < start+want && !blocked; i++ {
		p := pods[i]
		if p != nil && !activePod(p) {
			_ = c.delete(res("pods"), p, metav1.DeletePropagationBackground)
			p = nil
		}
		if p == nil {
			tmpl, rev := &s.Spec.Template, cur.Name
			if i < partition && oldRev != "" && oldRev != cur.Name {
				for _, r := range revs {
					if r.Name == oldRev {
						old := s.DeepCopy()
						if json.Unmarshal(r.Data.Raw, old) == nil {
							tmpl, rev = &old.Spec.Template, oldRev
						}
					}
				}
			}
			p = c.newStatefulPod(s, tmpl, rev, i)
			if p == nil {
				return
			}
			pods[i] = p
		}
		blocked = !parallel && !podReady(p)
	}
	var surplus []int
	for i := range pods {
		if i < start || i >= start+want {
			surplus = append(surplus, i)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(surplus)))
	for _, i := range surplus {
		if err := c.delete(res("pods"), pods[i], metav1.DeletePropagationBackground); err == nil {
			c.recordEvent(s, "StatefulSet", corev1.EventTypeNormal, "SuccessfulDelete", fmt.Sprintf("delete Pod %s in StatefulSet %s successful", pods[i].Name, s.Name), "statefulset-controller", "")
			if p := s.Spec.PersistentVolumeClaimRetentionPolicy; p != nil && p.WhenScaled == appsv1.DeletePersistentVolumeClaimRetentionPolicyType {
				for _, t := range s.Spec.VolumeClaimTemplates {
					if o, err := c.Store.Get(gvrPVCs, s.Namespace, t.Name+"-"+pods[i].Name); err == nil {
						_ = c.delete(res("persistentvolumeclaims"), o, metav1.DeletePropagationBackground)
					}
				}
			}
		}
		delete(pods, i)
	}
	// Rolling update: highest ordinal first, one at a time, wait until ready.
	if s.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType && !blocked {
		for i := start + want - 1; i >= max(start, partition); i-- {
			p := pods[i]
			if p == nil || !podReady(p) && p.Labels[revisionHashLabel] == cur.Name {
				break
			}
			if p.Labels[revisionHashLabel] != cur.Name {
				_ = c.delete(res("pods"), p, metav1.DeletePropagationBackground)
				c.recordEvent(s, "StatefulSet", corev1.EventTypeNormal, "SuccessfulDelete", fmt.Sprintf("delete Pod %s in StatefulSet %s successful", p.Name, s.Name), "statefulset-controller", "")
				pods[i] = c.newStatefulPod(s, &s.Spec.Template, cur.Name, i)
				break
			}
		}
	}
	st := appsv1.StatefulSetStatus{ObservedGeneration: s.Generation, UpdateRevision: cur.Name, CurrentRevision: oldRev, CollisionCount: ptr.To[int32](0)}
	if st.CurrentRevision == "" {
		st.CurrentRevision = cur.Name
	}
	for _, p := range pods {
		if p == nil {
			continue
		}
		st.Replicas++
		if podReady(p) {
			st.ReadyReplicas++
			st.AvailableReplicas++
		}
		if p.Labels[revisionHashLabel] == cur.Name {
			st.UpdatedReplicas++
		}
		if p.Labels[revisionHashLabel] == st.CurrentRevision {
			st.CurrentReplicas++
		}
	}
	if st.UpdatedReplicas == int32(want) && st.ReadyReplicas == int32(want) && st.Replicas == int32(want) {
		st.CurrentRevision, st.CurrentReplicas = cur.Name, st.UpdatedReplicas
	}
	s.Status = st
	_, _ = c.Store.Update(gvrStatefulSets, s)
}

func (c *Cluster) newStatefulPod(s *appsv1.StatefulSet, tmpl *corev1.PodTemplateSpec, rev string, i int) *corev1.Pod {
	name := fmt.Sprintf("%s-%d", s.Name, i)
	claims := map[string]string{}
	for _, t := range s.Spec.VolumeClaimTemplates {
		claim := t.DeepCopy()
		claim.Name, claim.Namespace = t.Name+"-"+name, s.Namespace
		claim.Labels = maps.Clone(s.Spec.Selector.MatchLabels)
		maps.Copy(claim.Labels, t.Labels)
		claims[t.Name] = claim.Name
		if _, err := c.Store.Get(gvrPVCs, s.Namespace, claim.Name); err == nil {
			continue
		}
		if _, err := c.create(res("persistentvolumeclaims"), claim, false); err != nil {
			c.recordEvent(s, "StatefulSet", corev1.EventTypeWarning, "FailedCreate", fmt.Sprintf("create Claim %s for Pod %s in StatefulSet %s failed error: %s", claim.Name, name, s.Name, err), "statefulset-controller", "")
			return nil
		}
		c.recordEvent(s, "StatefulSet", corev1.EventTypeNormal, "SuccessfulCreate", fmt.Sprintf("create Claim %s Pod %s in StatefulSet %s success", claim.Name, name, s.Name), "statefulset-controller", "")
	}
	p, err := c.newPod(s, "StatefulSet", "statefulset-controller", name, tmpl, func(p *corev1.Pod) {
		p.Labels[podNameLabel] = name
		p.Labels[appsv1.PodIndexLabel] = strconv.Itoa(i)
		p.Labels[revisionHashLabel] = rev
		p.Spec.Hostname, p.Spec.Subdomain = name, s.Spec.ServiceName
		var vols []corev1.Volume
		for _, t := range s.Spec.VolumeClaimTemplates {
			vols = append(vols, corev1.Volume{Name: t.Name, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claims[t.Name]}}})
		}
		for _, v := range p.Spec.Volumes {
			if claims[v.Name] == "" {
				vols = append(vols, v)
			}
		}
		p.Spec.Volumes = vols
	})
	if err != nil {
		return nil
	}
	return p
}

// ---------------------------------------------------------------------------
// DaemonSets

// addDaemonTolerations adds what the DaemonSet controller adds to its pods.
func addDaemonTolerations(s *corev1.PodSpec) {
	add := func(key string, effect corev1.TaintEffect) {
		for _, t := range s.Tolerations {
			if t.Key == key && t.Effect == effect {
				return
			}
		}
		s.Tolerations = append(s.Tolerations, corev1.Toleration{Key: key, Operator: corev1.TolerationOpExists, Effect: effect})
	}
	add(corev1.TaintNodeNotReady, corev1.TaintEffectNoExecute)
	add(corev1.TaintNodeUnreachable, corev1.TaintEffectNoExecute)
	add(corev1.TaintNodeDiskPressure, corev1.TaintEffectNoSchedule)
	add(corev1.TaintNodeMemoryPressure, corev1.TaintEffectNoSchedule)
	add(corev1.TaintNodePIDPressure, corev1.TaintEffectNoSchedule)
	add(corev1.TaintNodeUnschedulable, corev1.TaintEffectNoSchedule)
	if s.HostNetwork {
		add(corev1.TaintNodeNetworkUnavailable, corev1.TaintEffectNoSchedule)
	}
}

func (c *Cluster) syncDaemonSets() {
	nodes := listTyped[*corev1.Node](c, gvrNodes, "")
	for _, d := range listTyped[*appsv1.DaemonSet](c, gvrDaemonSets, "") {
		c.syncDaemonSet(d, nodes)
	}
}

func (c *Cluster) syncDaemonSet(d *appsv1.DaemonSet, nodes []*corev1.Node) {
	_, cur := c.syncRevisions(d, "DaemonSet", &d.Spec.Template, ptr.Deref(d.Spec.RevisionHistoryLimit, 10))
	hash := cur.Labels[revisionHashLabel]
	byNode := map[string]*corev1.Pod{}
	for _, p := range c.ownedPods(string(d.UID), d.Namespace) {
		if !activePod(p) {
			_ = c.delete(res("pods"), p, metav1.DeletePropagationBackground)
			continue
		}
		byNode[p.Spec.NodeName] = p
	}
	spec := d.Spec.Template.Spec.DeepCopy()
	addDaemonTolerations(spec)
	st := appsv1.DaemonSetStatus{ObservedGeneration: d.Generation}
	create := func(n *corev1.Node) *corev1.Pod {
		p, err := c.newPod(d, "DaemonSet", "daemonset-controller", c.podName("DaemonSet", d.Namespace, d.Name, d.Name+"-"), &d.Spec.Template, func(p *corev1.Pod) {
			p.Labels[revisionHashLabel] = hash
			p.Labels["pod-template-generation"] = strconv.FormatInt(d.Generation, 10)
			addDaemonTolerations(&p.Spec)
			p.Spec.NodeName = n.Name
		})
		if err != nil {
			return nil
		}
		c.recordEvent(p, "Pod", corev1.EventTypeNormal, "Scheduled", fmt.Sprintf("Successfully assigned %s/%s to %s", p.Namespace, p.Name, n.Name), "default-scheduler", "")
		return p
	}
	var outdated []*corev1.Node
	eligible := map[string]bool{}
	notReady := 0
	for _, n := range nodes {
		fits := nodeSelected(spec, n) == ""
		for _, t := range nodeTaints(n) {
			if t.Effect != corev1.TaintEffectPreferNoSchedule && !tolerates(spec.Tolerations, t) {
				fits = false
			}
		}
		p := byNode[n.Name]
		if !fits {
			if p != nil {
				_ = c.delete(res("pods"), p, metav1.DeletePropagationBackground)
			}
			continue
		}
		eligible[n.Name] = true
		st.DesiredNumberScheduled++
		if p == nil {
			if p = create(n); p == nil {
				continue
			}
			byNode[n.Name] = p
		}
		st.CurrentNumberScheduled++
		if !podReady(p) {
			notReady++
		}
		if p.Labels[revisionHashLabel] != hash {
			outdated = append(outdated, n)
		}
	}
	for node, p := range byNode {
		if !eligible[node] {
			if _, err := c.Store.Get(gvrPods, p.Namespace, p.Name); err == nil {
				_ = c.delete(res("pods"), p, metav1.DeletePropagationBackground)
			}
		}
	}
	if d.Spec.UpdateStrategy.Type != appsv1.OnDeleteDaemonSetStrategyType && len(outdated) > 0 {
		unavailable := 1
		if ru := d.Spec.UpdateStrategy.RollingUpdate; ru != nil && ru.MaxUnavailable != nil {
			if n, err := intstr.GetScaledValueFromIntOrPercent(ru.MaxUnavailable, int(st.DesiredNumberScheduled), true); err == nil && n > 0 {
				unavailable = n
			}
		}
		for _, n := range outdated {
			old := byNode[n.Name]
			if podReady(old) {
				if notReady >= unavailable {
					continue
				}
				notReady++
			}
			_ = c.delete(res("pods"), old, metav1.DeletePropagationBackground)
			c.recordEvent(d, "DaemonSet", corev1.EventTypeNormal, "SuccessfulDelete", "Deleted pod: "+old.Name, "daemonset-controller", "")
			byNode[n.Name] = create(n)
		}
	}
	for node := range eligible {
		p := byNode[node]
		if p == nil {
			continue
		}
		if podReady(p) {
			st.NumberReady++
			st.NumberAvailable++
		}
		if p.Labels[revisionHashLabel] == hash {
			st.UpdatedNumberScheduled++
		}
	}
	st.NumberUnavailable = st.DesiredNumberScheduled - st.NumberAvailable
	d.Status = st
	_, _ = c.Store.Update(gvrDaemonSets, d)
}

// ---------------------------------------------------------------------------
// Jobs

func jobFinished(j *batchv1.Job) (bool, batchv1.JobConditionType) {
	for _, cond := range j.Status.Conditions {
		if (cond.Type == batchv1.JobComplete || cond.Type == batchv1.JobFailed) && cond.Status == corev1.ConditionTrue {
			return true, cond.Type
		}
	}
	return false, ""
}

func (c *Cluster) syncJobs() {
	for _, j := range listTyped[*batchv1.Job](c, gvrJobs, "") {
		c.syncJob(j)
	}
}

func (c *Cluster) finishJob(j *batchv1.Job, t batchv1.JobConditionType, reason, msg string) {
	now := c.now()
	pre := batchv1.JobSuccessCriteriaMet
	if t == batchv1.JobFailed {
		pre = batchv1.JobFailureTarget
	}
	for _, ct := range []batchv1.JobConditionType{pre, t} {
		j.Status.Conditions = append(j.Status.Conditions, batchv1.JobCondition{Type: ct, Status: corev1.ConditionTrue, Reason: reason, Message: msg, LastProbeTime: now, LastTransitionTime: now})
	}
	if t == batchv1.JobComplete {
		j.Status.CompletionTime = &now
		c.recordEvent(j, "Job", corev1.EventTypeNormal, "Completed", "Job completed", "job-controller", "")
	} else {
		c.recordEvent(j, "Job", corev1.EventTypeWarning, reason, msg, "job-controller", "")
	}
}

func (c *Cluster) syncJob(j *batchv1.Job) {
	now := c.now()
	if done, _ := jobFinished(j); done {
		if ttl := j.Spec.TTLSecondsAfterFinished; ttl != nil {
			end := j.Status.Conditions[len(j.Status.Conditions)-1].LastTransitionTime
			if !now.Before(ptr.To(metav1.NewTime(end.Add(time.Duration(*ttl) * time.Second)))) {
				_ = c.delete(res("jobs"), j, metav1.DeletePropagationBackground)
			}
		}
		return
	}
	pods := c.ownedPods(string(j.UID), j.Namespace)
	var active []*corev1.Pod
	var succeeded, failed, ready int32
	doneIdx := map[string]bool{}
	var lastFail time.Time
	for _, p := range pods {
		idx := p.Annotations[batchv1.JobCompletionIndexAnnotation]
		switch p.Status.Phase {
		case corev1.PodSucceeded:
			if idx != "" && doneIdx[idx] {
				continue
			}
			doneIdx[idx] = true
			succeeded++
		case corev1.PodFailed:
			failed++
			for _, cs := range p.Status.ContainerStatuses {
				if t := cs.State.Terminated; t != nil && t.FinishedAt.After(lastFail) {
					lastFail = t.FinishedAt.Time
				}
			}
		default:
			active = append(active, p)
			if podReady(p) {
				ready++
			}
			// With restartPolicy OnFailure, restarts count as failures.
			if p.Spec.RestartPolicy == corev1.RestartPolicyOnFailure {
				for _, cs := range p.Status.ContainerStatuses {
					if cs.RestartCount > *j.Spec.BackoffLimit {
						failed = cs.RestartCount
					}
				}
			}
		}
	}
	stop := func() {
		for _, p := range active {
			if err := c.delete(res("pods"), p, metav1.DeletePropagationBackground); err == nil {
				c.recordEvent(j, "Job", corev1.EventTypeNormal, "SuccessfulDelete", "Deleted pod: "+p.Name, "job-controller", "")
			}
		}
		active, ready = nil, 0
	}
	parallelism := ptr.Deref(j.Spec.Parallelism, 1)
	suspended := ptr.Deref(j.Spec.Suspend, false)
	indexed := ptr.Deref(j.Spec.CompletionMode, batchv1.NonIndexedCompletion) == batchv1.IndexedCompletion
	j.Status.Conditions = withoutSuspended(j.Status.Conditions, suspended)
	if suspended {
		stop()
		j.Status.StartTime = nil
		if len(j.Status.Conditions) == 0 {
			j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobSuspended, Status: corev1.ConditionTrue, Reason: "JobSuspended", Message: "Job suspended", LastProbeTime: now, LastTransitionTime: now}}
			c.recordEvent(j, "Job", corev1.EventTypeNormal, "Suspended", "Job suspended", "job-controller", "")
		}
	} else if j.Status.StartTime == nil {
		j.Status.StartTime = &now
	}
	want := succeeded + parallelism
	complete := false
	if j.Spec.Completions != nil {
		want = *j.Spec.Completions
		complete = succeeded >= *j.Spec.Completions
	} else if succeeded > 0 {
		want = 0 // work queue: no new pods after the first success
		complete = len(active) == 0
	}
	switch {
	case suspended:
	case failed > *j.Spec.BackoffLimit:
		stop()
		c.finishJob(j, batchv1.JobFailed, "BackoffLimitExceeded", "Job has reached the specified backoff limit")
	case j.Spec.ActiveDeadlineSeconds != nil && now.Sub(j.Status.StartTime.Time) >= time.Duration(*j.Spec.ActiveDeadlineSeconds)*time.Second && !complete:
		stop()
		c.finishJob(j, batchv1.JobFailed, "DeadlineExceeded", "Job was active longer than specified deadline")
	case complete:
		stop()
		c.finishJob(j, batchv1.JobComplete, "CompletionsReached", "Reached expected number of succeeded pods")
	default:
		need := min(parallelism, want-succeeded) - int32(len(active))
		backoff := time.Duration(0)
		if failed > 0 {
			backoff = min(10*time.Second<<(failed-1), 10*time.Minute)
		}
		for ; need < 0 && len(active) > 0; need++ {
			_ = c.delete(res("pods"), active[len(active)-1], metav1.DeletePropagationBackground)
			active = active[:len(active)-1]
		}
		for ; need > 0 && now.Sub(lastFail) >= backoff; need-- {
			prefix, idx := j.Name+"-", ""
			if indexed {
				used := maps.Clone(doneIdx)
				for _, p := range active {
					used[p.Annotations[batchv1.JobCompletionIndexAnnotation]] = true
				}
				for i := 0; ; i++ {
					if idx = strconv.Itoa(i); !used[idx] {
						break
					}
				}
				prefix += idx + "-"
			}
			p, err := c.newPod(j, "Job", "job-controller", c.podName("Job", j.Namespace, j.Name, prefix), &j.Spec.Template, func(p *corev1.Pod) {
				if !indexed {
					return
				}
				if p.Annotations == nil {
					p.Annotations = map[string]string{}
				}
				p.Annotations[batchv1.JobCompletionIndexAnnotation] = idx
				p.Labels[batchv1.JobCompletionIndexAnnotation] = idx
				p.Spec.Hostname = j.Name + "-" + idx
				for i := range p.Spec.Containers {
					p.Spec.Containers[i].Env = append(p.Spec.Containers[i].Env, corev1.EnvVar{Name: "JOB_COMPLETION_INDEX",
						ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.labels['batch.kubernetes.io/job-completion-index']"}}})
				}
			})
			if err != nil {
				break
			}
			active = append(active, p)
		}
	}
	j.Status.Active, j.Status.Succeeded, j.Status.Failed = int32(len(active)), succeeded, failed
	j.Status.Ready, j.Status.Terminating = ptr.To(ready), ptr.To[int32](0)
	j.Status.UncountedTerminatedPods = &batchv1.UncountedTerminatedPods{}
	_, _ = c.Store.Update(gvrJobs, j)
}

func withoutSuspended(conds []batchv1.JobCondition, suspended bool) []batchv1.JobCondition {
	if suspended || len(conds) == 0 || conds[0].Type != batchv1.JobSuspended {
		return conds
	}
	return conds[1:]
}

// ---------------------------------------------------------------------------
// CronJobs

func (c *Cluster) syncCronJobs() {
	now := c.now()
	for _, cj := range listTyped[*batchv1.CronJob](c, gvrCronJobs, "") {
		c.syncCronJob(cj, now)
	}
}

func (c *Cluster) syncCronJob(cj *batchv1.CronJob, now metav1.Time) {
	var active []corev1.ObjectReference
	var running, ok, failed []*batchv1.Job
	for _, j := range listTyped[*batchv1.Job](c, gvrJobs, cj.Namespace) {
		if !isControlledBy(j, cj.UID) {
			continue
		}
		switch done, t := jobFinished(j); {
		case !done:
			running = append(running, j)
			active = append(active, corev1.ObjectReference{APIVersion: "batch/v1", Kind: "Job", Namespace: j.Namespace, Name: j.Name, UID: j.UID, ResourceVersion: ""})
		case t == batchv1.JobComplete:
			ok = append(ok, j)
			if end := j.Status.CompletionTime; end != nil && (cj.Status.LastSuccessfulTime == nil || cj.Status.LastSuccessfulTime.Before(end)) {
				cj.Status.LastSuccessfulTime = end
			}
		default:
			failed = append(failed, j)
		}
	}
	prune := func(jobs []*batchv1.Job, limit int32) {
		sort.Slice(jobs, func(i, k int) bool { return jobs[i].CreationTimestamp.Before(&jobs[k].CreationTimestamp) })
		for len(jobs) > int(limit) {
			_ = c.delete(res("jobs"), jobs[0], metav1.DeletePropagationBackground)
			jobs = jobs[1:]
		}
	}
	prune(ok, ptr.Deref(cj.Spec.SuccessfulJobsHistoryLimit, 3))
	prune(failed, ptr.Deref(cj.Spec.FailedJobsHistoryLimit, 1))
	sched, err := parseCron(cj.Spec.Schedule)
	if err == nil && !ptr.Deref(cj.Spec.Suspend, false) {
		loc := time.UTC
		if cj.Spec.TimeZone != nil {
			if l, err := time.LoadLocation(*cj.Spec.TimeZone); err == nil {
				loc = l
			}
		}
		since := cj.CreationTimestamp.Time
		if cj.Status.LastScheduleTime != nil {
			since = cj.Status.LastScheduleTime.Time
		}
		checked := "cron/" + string(cj.UID)
		if t := c.st.Scheduled[checked]; t.After(since) {
			since = t
		}
		if len(running) == 0 || cj.Spec.ConcurrencyPolicy != batchv1.ForbidConcurrent {
			c.st.Scheduled[checked] = now.Time
		}
		if at, due := sched.last(since.In(loc), now.In(loc)); due {
			late := cj.Spec.StartingDeadlineSeconds != nil && now.Sub(at) > time.Duration(*cj.Spec.StartingDeadlineSeconds)*time.Second
			switch {
			case late:
				cj.Status.LastScheduleTime = ptr.To(metav1.NewTime(at))
			case len(running) > 0 && cj.Spec.ConcurrencyPolicy == batchv1.ForbidConcurrent:
				c.recordEvent(cj, "CronJob", corev1.EventTypeNormal, "JobAlreadyActive", "Not starting job because prior execution is running and concurrency policy is Forbid", "cronjob-controller", "")
			default:
				if cj.Spec.ConcurrencyPolicy == batchv1.ReplaceConcurrent {
					for _, j := range running {
						_ = c.delete(res("jobs"), j, metav1.DeletePropagationBackground)
					}
					active = nil
				}
				ref := controllerRef("CronJob", cj.Name, string(cj.UID))
				ref.APIVersion = "batch/v1"
				t := cj.Spec.JobTemplate.DeepCopy()
				if t.Annotations == nil {
					t.Annotations = map[string]string{}
				}
				t.Annotations[batchv1.CronJobScheduledTimestampAnnotation] = at.Format(time.RFC3339)
				j := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", cj.Name, at.Unix()/60), Namespace: cj.Namespace, Labels: t.Labels, Annotations: t.Annotations,
					OwnerReferences: []metav1.OwnerReference{ref}}, Spec: t.Spec}
				if _, err := c.create(res("jobs"), j, false); err == nil {
					c.recordEvent(cj, "CronJob", corev1.EventTypeNormal, "SuccessfulCreate", "Created job "+j.Name, "cronjob-controller", "")
					active = append(active, corev1.ObjectReference{APIVersion: "batch/v1", Kind: "Job", Namespace: j.Namespace, Name: j.Name, UID: j.UID})
				} else if !apierrors.IsAlreadyExists(err) {
					c.recordEvent(cj, "CronJob", corev1.EventTypeWarning, "FailedCreate", "Error creating job: "+err.Error(), "cronjob-controller", "")
				}
				cj.Status.LastScheduleTime = ptr.To(metav1.NewTime(at))
			}
		}
	}
	cj.Status.Active = active
	_, _ = c.Store.Update(gvrCronJobs, cj)
}

// defaultJob fills in what the API server defaults, including the generated
// selector and labels.
func (c *Cluster) defaultJob(j *batchv1.Job) {
	s := &j.Spec
	if s.Completions == nil && s.Parallelism == nil {
		s.Completions, s.Parallelism = ptr.To[int32](1), ptr.To[int32](1)
	}
	if s.Parallelism == nil {
		s.Parallelism = ptr.To[int32](1)
	}
	if s.BackoffLimit == nil {
		s.BackoffLimit = ptr.To[int32](6)
	}
	if s.CompletionMode == nil {
		s.CompletionMode = ptr.To(batchv1.NonIndexedCompletion)
	}
	if s.Suspend == nil {
		s.Suspend = ptr.To(false)
	}
	if s.PodReplacementPolicy == nil {
		s.PodReplacementPolicy = ptr.To(batchv1.TerminatingOrFailed)
	}
	if s.Selector == nil && !ptr.Deref(s.ManualSelector, false) {
		uid := string(j.UID)
		if s.Template.Labels == nil {
			s.Template.Labels = map[string]string{}
		}
		for k, v := range map[string]string{batchv1.ControllerUidLabel: uid, batchv1.JobNameLabel: j.Name, "controller-uid": uid, "job-name": j.Name} {
			s.Template.Labels[k] = v
		}
		if j.Labels == nil {
			j.Labels = maps.Clone(s.Template.Labels)
		}
		s.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{batchv1.ControllerUidLabel: uid}}
	}
	defaultPodSpec(&s.Template.Spec)
}
