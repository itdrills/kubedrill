package sim

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
)

const scheduleRetry = 5 * time.Second

func podRequests(spec *corev1.PodSpec) (cpu, mem int64) {
	for _, ct := range spec.Containers {
		if q, ok := ct.Resources.Requests[corev1.ResourceCPU]; ok {
			cpu += q.MilliValue()
		} else if q, ok := ct.Resources.Limits[corev1.ResourceCPU]; ok {
			cpu += q.MilliValue()
		}
		if q, ok := ct.Resources.Requests[corev1.ResourceMemory]; ok {
			mem += q.Value()
		} else if q, ok := ct.Resources.Limits[corev1.ResourceMemory]; ok {
			mem += q.Value()
		}
	}
	return
}

func tolerates(tols []corev1.Toleration, t corev1.Taint) bool {
	for _, tol := range tols {
		if tol.Effect != "" && tol.Effect != t.Effect {
			continue
		}
		if tol.Operator == corev1.TolerationOpExists && (tol.Key == "" || tol.Key == t.Key) {
			return true
		}
		if tol.Key == t.Key && (tol.Operator == "" || tol.Operator == corev1.TolerationOpEqual) && tol.Value == t.Value {
			return true
		}
	}
	return false
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func activePod(p *corev1.Pod) bool {
	return p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed
}

var unschedulableTaint = corev1.Taint{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule}

// nodeTaints returns the taints that matter for scheduling. The unschedulable
// taint is left out because the scheduler reports it separately.
func nodeTaints(n *corev1.Node) []corev1.Taint {
	var out []corev1.Taint
	for _, t := range n.Spec.Taints {
		if t.Key != corev1.TaintNodeUnschedulable {
			out = append(out, t)
		}
	}
	if !nodeReady(n) {
		out = append(out, corev1.Taint{Key: corev1.TaintNodeNotReady, Effect: corev1.TaintEffectNoSchedule})
	}
	return out
}

// nodeSelected checks nodeSelector and required node affinity.
func nodeSelected(spec *corev1.PodSpec, n *corev1.Node) string {
	if ok, err := nodeaffinity.GetRequiredNodeAffinity(&corev1.Pod{Spec: *spec}).Match(n); err != nil || !ok {
		return "node(s) didn't match Pod's node affinity/selector"
	}
	return ""
}

// preference scores preferred node affinity and PreferNoSchedule taints.
func preference(p *corev1.Pod, n *corev1.Node) float64 {
	score := 0.0
	if a := p.Spec.Affinity; a != nil && a.NodeAffinity != nil {
		if terms, err := nodeaffinity.NewPreferredSchedulingTerms(a.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution); err == nil {
			score += float64(terms.Score(n))
		}
	}
	for _, t := range n.Spec.Taints {
		if t.Effect == corev1.TaintEffectPreferNoSchedule && !tolerates(p.Spec.Tolerations, t) {
			score -= 10
		}
	}
	return score
}

// interPod checks pod (anti-)affinity, topology spread and host ports.
func (c *Cluster) interPod(p *corev1.Pod, n *corev1.Node, nodes []*corev1.Node, pods []*corev1.Pod) string {
	byName := map[string]*corev1.Node{}
	for _, x := range nodes {
		byName[x.Name] = x
	}
	// count returns how many matching pods run per value of a topology key.
	count := func(sel *metav1.LabelSelector, key string, namespaces []string) (map[string]int, labels.Selector) {
		s, err := metav1.LabelSelectorAsSelector(sel)
		if err != nil {
			s = labels.Nothing()
		}
		if len(namespaces) == 0 {
			namespaces = []string{p.Namespace}
		}
		out := map[string]int{}
		for _, q := range pods {
			node := byName[q.Spec.NodeName]
			if node != nil && activePod(q) && slices.Contains(namespaces, q.Namespace) && s.Matches(labels.Set(q.Labels)) {
				out[node.Labels[key]]++
			}
		}
		return out, s
	}
	if a := p.Spec.Affinity; a != nil {
		if a.PodAffinity != nil {
			for _, t := range a.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
				m, s := count(t.LabelSelector, t.TopologyKey, t.Namespaces)
				first := len(m) == 0 && s.Matches(labels.Set(p.Labels)) // the first pod of a group may start
				if v, ok := n.Labels[t.TopologyKey]; !ok || m[v] == 0 && !first {
					return "node(s) didn't match pod affinity rules"
				}
			}
		}
		if a.PodAntiAffinity != nil {
			for _, t := range a.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
				m, _ := count(t.LabelSelector, t.TopologyKey, t.Namespaces)
				if v, ok := n.Labels[t.TopologyKey]; ok && m[v] > 0 {
					return "node(s) didn't match pod anti-affinity rules"
				}
			}
		}
	}
	for _, t := range p.Spec.TopologySpreadConstraints {
		if t.WhenUnsatisfiable != corev1.DoNotSchedule {
			continue
		}
		v, ok := n.Labels[t.TopologyKey]
		if !ok {
			return "node(s) didn't match pod topology spread constraints (missing required label)"
		}
		m, s := count(t.LabelSelector, t.TopologyKey, nil)
		least := -1
		for _, x := range nodes {
			if xv, ok := x.Labels[t.TopologyKey]; ok && nodeSelected(&p.Spec, x) == "" && (least < 0 || m[xv] < least) {
				least = m[xv]
			}
		}
		self := 0
		if s.Matches(labels.Set(p.Labels)) {
			self = 1
		}
		if m[v]+self-max(least, 0) > int(t.MaxSkew) {
			return "node(s) didn't match pod topology spread constraints"
		}
	}
	for _, q := range pods {
		if q.Spec.NodeName != n.Name || !activePod(q) {
			continue
		}
		for _, a := range p.Spec.Containers {
			for _, ap := range a.Ports {
				for _, b := range q.Spec.Containers {
					for _, bp := range b.Ports {
						if ap.HostPort != 0 && ap.HostPort == bp.HostPort && ap.Protocol == bp.Protocol {
							return "node(s) didn't have free ports for the requested pod ports"
						}
					}
				}
			}
		}
	}
	return ""
}

// unschedulable records why a pod stays Pending.
func (c *Cluster) unschedulable(p *corev1.Pod, msg string, now time.Time) {
	c.st.Scheduled[string(p.UID)] = now
	c.recordEvent(p, "Pod", corev1.EventTypeWarning, "FailedScheduling", msg, "default-scheduler", "")
	cond := corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: msg, LastTransitionTime: metav1.NewTime(now)}
	if len(p.Status.Conditions) == 1 && p.Status.Conditions[0].Message == msg {
		cond.LastTransitionTime = p.Status.Conditions[0].LastTransitionTime
	}
	p.Status.Conditions = []corev1.PodCondition{cond}
	p.Status.Phase = corev1.PodPending
	_, _ = c.Store.Update(gvrPods, p)
}

// syncNodes keeps the unschedulable taint in line with spec.unschedulable and
// evicts pods that do not tolerate NoExecute taints.
func (c *Cluster) syncNodes() {
	now := c.Clock.Now()
	for _, n := range listTyped[*corev1.Node](c, gvrNodes, "") {
		i := slices.IndexFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.Key == corev1.TaintNodeUnschedulable })
		if n.Spec.Unschedulable != (i >= 0) {
			if i >= 0 {
				n.Spec.Taints = slices.Delete(n.Spec.Taints, i, i+1)
			} else {
				added := c.now()
				n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: unschedulableTaint.Key, Effect: unschedulableTaint.Effect, TimeAdded: &added})
			}
			_, _ = c.Store.Update(gvrNodes, n)
		}
		for _, t := range n.Spec.Taints {
			if t.Effect != corev1.TaintEffectNoExecute {
				continue
			}
			for _, p := range listTyped[*corev1.Pod](c, gvrPods, "") {
				if p.Spec.NodeName != n.Name || p.Annotations[staticAnnotation] != "" {
					continue
				}
				wait, tolerated := tolerationSeconds(p.Spec.Tolerations, t)
				since := "taint/" + string(p.UID)
				if tolerated {
					if wait == nil {
						continue
					}
					if _, ok := c.st.Scheduled[since]; !ok {
						c.st.Scheduled[since] = now
					}
					if now.Sub(c.st.Scheduled[since]) < time.Duration(*wait)*time.Second {
						continue
					}
				}
				delete(c.st.Scheduled, since)
				c.recordEvent(p, "Pod", corev1.EventTypeNormal, "TaintManagerEviction", fmt.Sprintf("Marking for deletion Pod %s/%s", p.Namespace, p.Name), "taint-eviction-controller", "")
				_ = c.delete(res("pods"), p, metav1.DeletePropagationBackground)
			}
		}
	}
}

func tolerationSeconds(tols []corev1.Toleration, t corev1.Taint) (*int64, bool) {
	for _, tol := range tols {
		if tolerates([]corev1.Toleration{tol}, t) {
			return tol.TolerationSeconds, true
		}
	}
	return nil, false
}

// syncScheduler binds pending pods to nodes using filters (taints, node
// selector, resources) and a least-allocated score.
func (c *Cluster) syncScheduler() {
	now := c.Clock.Now()
	nodes := listTyped[*corev1.Node](c, gvrNodes, "")
	pods := listTyped[*corev1.Pod](c, gvrPods, "")
	usedCPU := map[string]int64{}
	usedMem := map[string]int64{}
	count := map[string]int{}
	for _, p := range pods {
		if p.Spec.NodeName != "" && activePod(p) {
			cpu, mem := podRequests(&p.Spec)
			usedCPU[p.Spec.NodeName] += cpu
			usedMem[p.Spec.NodeName] += mem
			count[p.Spec.NodeName]++
		}
	}
	for _, p := range pods {
		if p.Spec.NodeName != "" || p.Spec.SchedulerName != corev1.DefaultSchedulerName {
			continue
		}
		if last, ok := c.st.Scheduled[string(p.UID)]; ok && now.Before(last.Add(scheduleRetry)) {
			continue
		}
		cpu, mem := podRequests(&p.Spec)
		if len(p.Spec.SchedulingGates) > 0 {
			continue
		}
		if msg := c.claimsPending(p); msg != "" {
			c.unschedulable(p, fmt.Sprintf("0/%d nodes are available: %s. preemption: 0/%d nodes are available: %d Preemption is not helpful for scheduling.", len(nodes), msg, len(nodes), len(nodes)), now)
			continue
		}
		reasons := map[string]int{}
		var feasible []*corev1.Node
		for _, n := range nodes {
			var why []string
			// Like the real scheduler, the first failing filter names the reason.
			if n.Spec.Unschedulable && !tolerates(p.Spec.Tolerations, unschedulableTaint) {
				why = append(why, "node(s) were unschedulable")
			}
			for _, t := range nodeTaints(n) {
				if len(why) == 0 && t.Effect != corev1.TaintEffectPreferNoSchedule && !tolerates(p.Spec.Tolerations, t) {
					why = append(why, fmt.Sprintf("node(s) had untolerated taint {%s: %s}", t.Key, t.Value))
				}
			}
			if len(why) == 0 {
				if w := nodeSelected(&p.Spec, n); w != "" {
					why = append(why, w)
				} else if w := c.interPod(p, n, nodes, pods); w != "" {
					why = append(why, w)
				} else if w := c.volumeConflict(p, n); w != "" {
					why = append(why, w)
				}
			}
			if len(why) == 0 {
				alloc := n.Status.Allocatable
				ac := alloc[corev1.ResourceCPU]
				am := alloc[corev1.ResourceMemory]
				ap := alloc[corev1.ResourcePods]
				if count[n.Name]+1 > int(ap.Value()) {
					why = append(why, "Too many pods")
				}
				if usedCPU[n.Name]+cpu > ac.MilliValue() {
					why = append(why, "Insufficient cpu")
				}
				if usedMem[n.Name]+mem > am.Value() {
					why = append(why, "Insufficient memory")
				}
			}
			if len(why) == 0 {
				feasible = append(feasible, n)
			}
			for _, w := range why {
				reasons[w]++
			}
		}
		if len(feasible) == 0 {
			var parts []string
			for r, n := range reasons {
				parts = append(parts, fmt.Sprintf("%d %s", n, r))
			}
			sort.Strings(parts)
			preemptHelpful := 0
			for r, n := range reasons {
				if strings.HasPrefix(r, "Insufficient") {
					preemptHelpful += n
				}
			}
			msg := fmt.Sprintf("0/%d nodes are available: %s. preemption: 0/%d nodes are available: ", len(nodes), strings.Join(parts, ", "), len(nodes))
			notHelpful := len(nodes) - preemptHelpful
			var pp []string
			if notHelpful > 0 {
				pp = append(pp, fmt.Sprintf("%d Preemption is not helpful for scheduling", notHelpful))
			}
			if preemptHelpful > 0 {
				pp = append(pp, fmt.Sprintf("%d No preemption victims found for incoming pod", preemptHelpful))
			}
			msg += strings.Join(pp, ", ") + "."
			c.unschedulable(p, msg, now)
			continue
		}
		best := feasible[0]
		bestScore := -1.0
		for _, n := range feasible {
			ac := n.Status.Allocatable[corev1.ResourceCPU]
			am := n.Status.Allocatable[corev1.ResourceMemory]
			score := freeFrac(ac, usedCPU[n.Name]+cpu, true) + freeFrac(am, usedMem[n.Name]+mem, false) + preference(p, n) - 0.01*float64(count[n.Name])
			if score > bestScore+1e-9 {
				best, bestScore = n, score
			}
		}
		delete(c.st.Scheduled, string(p.UID))
		p.Spec.NodeName = best.Name
		c.setAuto("Pod", p, "nodeName")
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(now)}}
		if _, err := c.Store.Update(gvrPods, p); err == nil {
			usedCPU[best.Name] += cpu
			usedMem[best.Name] += mem
			count[best.Name]++
			c.recordEvent(p, "Pod", corev1.EventTypeNormal, "Scheduled", fmt.Sprintf("Successfully assigned %s/%s to %s", p.Namespace, p.Name, best.Name), "default-scheduler", "")
		}
	}
}

func freeFrac(alloc resource.Quantity, used int64, milli bool) float64 {
	total := alloc.Value()
	if milli {
		total = alloc.MilliValue()
	}
	if total == 0 {
		return 0
	}
	return float64(total-used) / float64(total)
}
