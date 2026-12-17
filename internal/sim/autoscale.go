package sim

import (
	"fmt"
	"math"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

var (
	gvrHPAs = autoscalingv2.SchemeGroupVersion.WithResource("horizontalpodautoscalers")
	gvrPDBs = policyv1.SchemeGroupVersion.WithResource("poddisruptionbudgets")
)

// metricsDelay is how long metrics-server needs to see a new container.
const metricsDelay = 15 * time.Second

// Usage is the simulated consumption of a container.
type Usage struct {
	Container string
	MilliCPU  int64
	Memory    int64
}

// serviceLoad returns HTTP requests per second sent to each pod.
func (c *Cluster) serviceLoad() map[string]float64 {
	perSvc := map[string]float64{}
	for _, rt := range c.st.Pods {
		for _, ct := range rt.Containers {
			if ct.Phase == cRunning {
				for k, n := range ct.Plan.Load {
					perSvc[k] += n
				}
			}
		}
	}
	out := map[string]float64{}
	for k, n := range perSvc {
		name, ns, _ := strings.Cut(k, ".")
		o, err := c.Store.Get(gvrEndpoints, ns, name)
		if err != nil {
			continue
		}
		for _, ss := range o.(*corev1.Endpoints).Subsets {
			for _, a := range ss.Addresses {
				if a.TargetRef != nil {
					out[string(a.TargetRef.UID)] += n / float64(len(ss.Addresses))
				}
			}
		}
	}
	return out
}

func (c *Cluster) podUsage(p *corev1.Pod, load map[string]float64) []Usage {
	rt := c.st.Pods[string(p.UID)]
	if rt == nil {
		return nil
	}
	now := c.Clock.Now()
	var out []Usage
	for i := range p.Spec.Containers {
		spec := &p.Spec.Containers[i]
		ct := rt.ctr(spec.Name)
		if ct.Phase != cRunning || now.Sub(ct.StartedAt) < metricsDelay {
			continue
		}
		h := hash64(string(p.UID), spec.Name)
		prof := profileOf(spec.Image)
		u := Usage{Container: spec.Name, MilliCPU: int64(h % 3), Memory: prof.MemoryMB<<20 + int64(h%(3<<20))}
		if prof.Repo != "" && prof.NoShell && prof.Server == "" {
			u.MilliCPU = 8 + int64(h%40)
		}
		// Every request costs about 5 ms of CPU time.
		u.MilliCPU += int64(load[string(p.UID)] * 5)
		if ct.Plan.Busy {
			u.MilliCPU = 1000
		}
		if l, ok := spec.Resources.Limits[corev1.ResourceCPU]; ok {
			u.MilliCPU = min(u.MilliCPU, l.MilliValue())
		}
		if l, ok := spec.Resources.Limits[corev1.ResourceMemory]; ok {
			u.Memory = min(u.Memory, l.Value()*95/100)
		}
		out = append(out, u)
	}
	return out
}

// PodUsage returns the consumption of the containers of a pod; it is empty
// as long as metrics-server has no data.
func (c *Cluster) PodUsage(ns, name string) []Usage {
	c.mu.Lock()
	defer c.mu.Unlock()
	o, err := c.Store.Get(gvrPods, ns, name)
	if err != nil {
		return nil
	}
	return c.podUsage(o.(*corev1.Pod), c.serviceLoad())
}

// NodeUsage returns the consumption of a node.
func (c *Cluster) NodeUsage(name string) (milliCPU, memory int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	load := c.serviceLoad()
	h := hash64("node", name)
	milliCPU, memory = 35+int64(h%30), 420<<20+int64(h%(60<<20))
	for _, p := range listTyped[*corev1.Pod](c, gvrPods, "") {
		if p.Spec.NodeName != name {
			continue
		}
		for _, u := range c.podUsage(p, load) {
			milliCPU += u.MilliCPU
			memory += u.Memory
		}
	}
	if o, err := c.Store.Get(gvrNodes, "", name); err == nil {
		milliCPU = min(milliCPU, o.(*corev1.Node).Status.Capacity.Cpu().MilliValue())
	}
	return milliCPU, memory
}

// ---------------------------------------------------------------------------
// HorizontalPodAutoscaler

func (c *Cluster) syncHPAs() {
	now := c.Clock.Now()
	for _, h := range listTyped[*autoscalingv2.HorizontalPodAutoscaler](c, gvrHPAs, "") {
		key := "hpa/" + string(h.UID)
		if last, ok := c.st.Scheduled[key]; ok && now.Sub(last) < 15*time.Second {
			continue
		}
		if now.Sub(h.CreationTimestamp.Time) < 2*time.Second && h.Status.CurrentReplicas == 0 {
			continue
		}
		c.st.Scheduled[key] = now
		c.syncHPA(h, now)
	}
}

func hpaCondition(h *autoscalingv2.HorizontalPodAutoscaler, t autoscalingv2.HorizontalPodAutoscalerConditionType, ok bool, reason, msg string, now metav1.Time) {
	s := corev1.ConditionFalse
	if ok {
		s = corev1.ConditionTrue
	}
	for i := range h.Status.Conditions {
		if cond := &h.Status.Conditions[i]; cond.Type == t {
			if cond.Status != s {
				cond.LastTransitionTime = now
			}
			cond.Status, cond.Reason, cond.Message = s, reason, msg
			return
		}
	}
	h.Status.Conditions = append(h.Status.Conditions, autoscalingv2.HorizontalPodAutoscalerCondition{Type: t, Status: s, Reason: reason, Message: msg, LastTransitionTime: now})
}

func (c *Cluster) syncHPA(h *autoscalingv2.HorizontalPodAutoscaler, now time.Time) {
	mnow := metav1.NewTime(now)
	ref := h.Spec.ScaleTargetRef
	set := func(t autoscalingv2.HorizontalPodAutoscalerConditionType, ok bool, reason, msg string) {
		hpaCondition(h, t, ok, reason, msg, mnow)
	}
	defer func() { _, _ = c.Store.Update(gvrHPAs, h) }()
	var replicas *int32
	var sel *metav1.LabelSelector
	var store func()
	switch ref.Kind {
	case "Deployment":
		if o, err := c.Store.Get(gvrDeployments, h.Namespace, ref.Name); err == nil {
			d := o.(*appsv1.Deployment)
			replicas, sel, store = d.Spec.Replicas, d.Spec.Selector, func() { d.Spec.Replicas = replicas; d.Generation++; _, _ = c.Store.Update(gvrDeployments, d) }
		}
	case "StatefulSet":
		if o, err := c.Store.Get(gvrStatefulSets, h.Namespace, ref.Name); err == nil {
			s := o.(*appsv1.StatefulSet)
			replicas, sel, store = s.Spec.Replicas, s.Spec.Selector, func() { s.Spec.Replicas = replicas; s.Generation++; _, _ = c.Store.Update(gvrStatefulSets, s) }
		}
	case "ReplicaSet":
		if o, err := c.Store.Get(gvrReplicaSets, h.Namespace, ref.Name); err == nil {
			s := o.(*appsv1.ReplicaSet)
			replicas, sel, store = s.Spec.Replicas, s.Spec.Selector, func() { s.Spec.Replicas = replicas; s.Generation++; _, _ = c.Store.Update(gvrReplicaSets, s) }
		}
	}
	if replicas == nil {
		msg := fmt.Sprintf("the HPA controller was unable to get the target's current scale: %s.apps %q not found", strings.ToLower(ref.Kind)+"s", ref.Name)
		c.recordEvent(h, "HorizontalPodAutoscaler", corev1.EventTypeWarning, "FailedGetScale", strings.TrimPrefix(msg, "the HPA controller was unable to get the target's current scale: "), "horizontal-pod-autoscaler", "")
		set(autoscalingv2.AbleToScale, false, "FailedGetScale", msg)
		return
	}
	cur := *replicas
	h.Status.CurrentReplicas = cur
	if cur == 0 {
		set(autoscalingv2.ScalingActive, false, "ScalingDisabled", "scaling is disabled since the replica count of the target is zero")
		return
	}
	set(autoscalingv2.AbleToScale, true, "SucceededGetScale", "the HPA controller was able to get the target's current scale")
	load := c.serviceLoad()
	var pods []*corev1.Pod
	for _, p := range listTyped[*corev1.Pod](c, gvrPods, h.Namespace) {
		if selects(sel, p.Labels) && activePod(p) {
			pods = append(pods, p)
		}
	}
	desired, reason, above := int32(0), "", ""
	var statuses []autoscalingv2.MetricStatus
	fail := func(res, msg string) {
		set(autoscalingv2.ScalingActive, false, "FailedGetResourceMetric", "the HPA was unable to compute the replica count: "+msg)
		c.recordEvent(h, "HorizontalPodAutoscaler", corev1.EventTypeWarning, "FailedGetResourceMetric", msg, "horizontal-pod-autoscaler", "")
		c.recordEvent(h, "HorizontalPodAutoscaler", corev1.EventTypeWarning, "FailedComputeMetricsReplicas", fmt.Sprintf("invalid metrics (1 invalid out of 1), first error is: failed to get %s resource metric value: %s", res, msg), "horizontal-pod-autoscaler", "")
	}
	for _, m := range h.Spec.Metrics {
		if m.Type != autoscalingv2.ResourceMetricSourceType || m.Resource == nil {
			fail(string(m.Type), fmt.Sprintf("metrics of type %s are not available in the simulator", m.Type))
			continue
		}
		name := m.Resource.Name
		var used, requested, n int64
		missing := ""
		for _, p := range pods {
			for _, ct := range p.Spec.Containers {
				if q, ok := ct.Resources.Requests[name]; ok {
					if name == corev1.ResourceCPU {
						requested += q.MilliValue()
					} else {
						requested += q.Value()
					}
				} else if missing == "" {
					missing = fmt.Sprintf("missing request for %s in container %s of Pod %s", name, ct.Name, p.Name)
				}
			}
			if u := c.podUsage(p, load); len(u) > 0 {
				n++
				for _, x := range u {
					if name == corev1.ResourceCPU {
						used += x.MilliCPU
					} else {
						used += x.Memory
					}
				}
			}
		}
		st := autoscalingv2.MetricStatus{Type: m.Type, Resource: &autoscalingv2.ResourceMetricStatus{Name: name}}
		var ratio float64
		switch t := m.Resource.Target; {
		case t.Type == autoscalingv2.UtilizationMetricType && missing != "":
			fail(string(name), fmt.Sprintf("failed to get %s utilization: %s", name, missing))
			continue
		case n == 0:
			fail(string(name), fmt.Sprintf("unable to get metrics for resource %s: no metrics returned from resource metrics API", name))
			continue
		case t.Type == autoscalingv2.UtilizationMetricType:
			util := percent(float64(used)*float64(len(pods))/float64(n), float64(requested))
			st.Resource.Current.AverageUtilization = &util
			ratio = float64(util) / float64(ptr.Deref(t.AverageUtilization, 80))
			above = fmt.Sprintf("%s resource utilization (percentage of request)", name)
		default:
			want := float64(t.AverageValue.Value())
			if name == corev1.ResourceCPU {
				want = float64(t.AverageValue.MilliValue())
			}
			ratio = float64(used) / float64(n) / want
			above = fmt.Sprintf("%s resource", name)
		}
		q := resource.NewQuantity(used/n, resource.BinarySI)
		if name == corev1.ResourceCPU {
			q = resource.NewMilliQuantity(used/n, resource.DecimalSI)
		}
		st.Resource.Current.AverageValue = q
		statuses = append(statuses, st)
		d := cur
		if math.Abs(ratio-1) > 0.1 {
			d = int32(math.Ceil(ratio * float64(cur)))
		}
		if d > desired {
			desired, reason = d, above+" above target"
		}
	}
	if len(statuses) == 0 {
		return
	}
	h.Status.CurrentMetrics = statuses
	set(autoscalingv2.ScalingActive, true, "ValidMetricFound", "the HPA was able to successfully calculate a replica count from "+above)
	lo, hi := ptr.Deref(h.Spec.MinReplicas, 1), h.Spec.MaxReplicas
	if desired < cur {
		reason = "All metrics below target"
		// Scale down only after the recommendation was stable for 5 minutes.
		key := "hpadown/" + string(h.UID)
		window := 300 * time.Second
		if b := h.Spec.Behavior; b != nil && b.ScaleDown != nil && b.ScaleDown.StabilizationWindowSeconds != nil {
			window = time.Duration(*b.ScaleDown.StabilizationWindowSeconds) * time.Second
		}
		since, ok := c.st.Scheduled[key]
		if !ok {
			c.st.Scheduled[key] = now
			since = now
		}
		if now.Sub(since) < window && cur <= hi && cur > lo {
			desired = cur
			set(autoscalingv2.AbleToScale, true, "ScaleDownStabilized", "recent recommendations were higher than current one, applying the highest recent recommendation")
		}
	} else {
		delete(c.st.Scheduled, "hpadown/"+string(h.UID))
		desired = min(desired, max(2*cur, cur+4))
	}
	switch {
	case desired > hi:
		desired = hi
		set(autoscalingv2.ScalingLimited, true, "TooManyReplicas", "the desired replica count is more than the maximum replica count")
	case desired < lo:
		desired = lo
		set(autoscalingv2.ScalingLimited, true, "TooFewReplicas", "the desired replica count is less than the minimum replica count")
	default:
		set(autoscalingv2.ScalingLimited, false, "DesiredWithinRange", "the desired count is within the acceptable range")
	}
	if cur < lo {
		reason = "Current number of replicas below Spec.MinReplicas"
	} else if cur > hi {
		reason = "Current number of replicas above Spec.MaxReplicas"
	}
	h.Status.DesiredReplicas = desired
	if desired != cur {
		replicas = &desired
		store()
		h.Status.LastScaleTime = &mnow
		c.setAuto(ref.Kind, &metav1.ObjectMeta{Namespace: h.Namespace, Name: ref.Name}, fmt.Sprintf("replicas=%d", desired))
		c.recordEvent(h, "HorizontalPodAutoscaler", corev1.EventTypeNormal, "SuccessfulRescale", fmt.Sprintf("New size: %d; reason: %s", desired, reason), "horizontal-pod-autoscaler", "")
		set(autoscalingv2.AbleToScale, true, "SucceededRescale", fmt.Sprintf("the HPA controller was able to update the target scale to %d", desired))
	}
}

// ---------------------------------------------------------------------------
// PodDisruptionBudget

func (c *Cluster) syncPDBs() {
	for _, b := range listTyped[*policyv1.PodDisruptionBudget](c, gvrPDBs, "") {
		var expected, healthy int32
		for _, p := range listTyped[*corev1.Pod](c, gvrPods, b.Namespace) {
			if b.Spec.Selector != nil && selects(b.Spec.Selector, p.Labels) && activePod(p) {
				expected++
				if podReady(p) {
					healthy++
				}
			}
		}
		st := policyv1.PodDisruptionBudgetStatus{ObservedGeneration: b.Generation, ExpectedPods: expected, CurrentHealthy: healthy, Conditions: b.Status.Conditions}
		scaled := func(v *intstr.IntOrString) int32 {
			n, _ := intstr.GetScaledValueFromIntOrPercent(v, int(expected), true)
			return int32(n)
		}
		if b.Spec.MaxUnavailable != nil {
			st.DesiredHealthy = max(0, expected-scaled(b.Spec.MaxUnavailable))
		} else if b.Spec.MinAvailable != nil {
			st.DesiredHealthy = scaled(b.Spec.MinAvailable)
		}
		st.DisruptionsAllowed = max(0, healthy-st.DesiredHealthy)
		if expected == 0 {
			st.DisruptionsAllowed = 0
		}
		cond := metav1.Condition{Type: policyv1.DisruptionAllowedCondition, Status: metav1.ConditionFalse, Reason: policyv1.InsufficientPodsReason, ObservedGeneration: b.Generation, LastTransitionTime: c.now()}
		if st.DisruptionsAllowed > 0 {
			cond.Status, cond.Reason = metav1.ConditionTrue, policyv1.SufficientPodsReason
		}
		meta.SetStatusCondition(&st.Conditions, cond)
		b.Status = st
		_, _ = c.Store.Update(gvrPDBs, b)
	}
}

// Evict implements the Eviction API: it respects PodDisruptionBudgets.
func (c *Cluster) Evict(ns, name string, dryRun bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	o, err := c.Store.Get(gvrPods, ns, name)
	if err != nil {
		return err
	}
	pod := o.(*corev1.Pod)
	if !podFinished(pod) && pod.Status.Phase != corev1.PodPending {
		c.syncPDBs()
		var budgets []*policyv1.PodDisruptionBudget
		for _, b := range listTyped[*policyv1.PodDisruptionBudget](c, gvrPDBs, ns) {
			if b.Spec.Selector != nil && selects(b.Spec.Selector, pod.Labels) {
				budgets = append(budgets, b)
			}
		}
		if len(budgets) > 1 {
			return apierrors.NewInternalError(fmt.Errorf("this pod has more than one PodDisruptionBudget, which the eviction subresource does not support"))
		}
		for _, b := range budgets {
			if !podReady(pod) && b.Status.CurrentHealthy >= b.Status.DesiredHealthy {
				continue
			}
			if b.Status.DisruptionsAllowed <= 0 {
				e := apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 0)
				e.ErrStatus.Details.Causes = append(e.ErrStatus.Details.Causes, metav1.StatusCause{Type: policyv1.DisruptionBudgetCause,
					Message: fmt.Sprintf("The disruption budget %s needs %d healthy pods and has %d currently", b.Name, b.Status.DesiredHealthy, b.Status.CurrentHealthy)})
				return e
			}
		}
	}
	if dryRun {
		return nil
	}
	if err := c.delete(res("pods"), pod, metav1.DeletePropagationBackground); err != nil {
		return err
	}
	c.reconcile()
	return nil
}
