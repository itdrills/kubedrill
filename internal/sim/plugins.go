package sim

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	psaapi "k8s.io/pod-security-admission/api"
	"k8s.io/pod-security-admission/policy"
	"k8s.io/utils/ptr"

	"github.com/itdrills/kubedrill/internal/registry"
)

var (
	gvrQuotas          = corev1.SchemeGroupVersion.WithResource("resourcequotas")
	gvrLimitRanges     = corev1.SchemeGroupVersion.WithResource("limitranges")
	gvrPriorityClasses = schedulingv1.SchemeGroupVersion.WithResource("priorityclasses")
	gvrRuntimeClasses  = nodev1.SchemeGroupVersion.WithResource("runtimeclasses")
)

// warn collects an admission warning for the client of the current request.
func (c *Cluster) warn(msg string) { c.warnings = append(c.warnings, msg) }

// TakeWarnings returns and clears the admission warnings of the last request.
func (c *Cluster) TakeWarnings() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.warnings
	c.warnings = nil
	return w
}

// admit runs the mutating and validating admission plugins that matter for
// learners. old is nil on create.
func (c *Cluster) admit(res *registry.Resource, obj, old runtime.Object) error {
	forbid := func(name string, format string, a ...any) error {
		return apierrors.NewForbidden(res.GVR.GroupResource(), name, fmt.Errorf(format, a...))
	}
	switch o := obj.(type) {
	case *corev1.Pod:
		if err := c.enforcePodSecurity(o, old); err != nil {
			return forbid(o.Name, "%w", err)
		}
		if old != nil {
			return nil
		}
		if err := c.admitPod(o); err != nil {
			return forbid(o.Name, "%w", err)
		}
		return nil
	case *corev1.PersistentVolumeClaim:
		if old == nil {
			if !slices.Contains(o.Finalizers, pvcProtection) {
				o.Finalizers = append(o.Finalizers, pvcProtection)
			}
			if o.Spec.StorageClassName == nil {
				if name := c.defaultStorageClass(); name != "" {
					o.Spec.StorageClassName = &name
				}
			}
			for _, lr := range listTyped[*corev1.LimitRange](c, gvrLimitRanges, o.Namespace) {
				if err := claimWithinLimits(lr, o); err != nil {
					return forbid(o.Name, "%w", err)
				}
			}
			return nil
		}
		was := old.(*corev1.PersistentVolumeClaim).Spec.Resources.Requests[corev1.ResourceStorage]
		if now := o.Spec.Resources.Requests[corev1.ResourceStorage]; now.Cmp(was) > 0 {
			if sc := c.storageClass(ptr.Deref(o.Spec.StorageClassName, "")); sc == nil || !ptr.Deref(sc.AllowVolumeExpansion, false) {
				return forbid(o.Name, "only dynamically provisioned pvc can be resized and the storageclass that provisions the pvc must support resize")
			}
		}
	case *corev1.PersistentVolume:
		if old == nil && !slices.Contains(o.Finalizers, pvProtection) {
			o.Finalizers = append(o.Finalizers, pvProtection)
		}
	}
	if tmpl := podTemplate(obj); tmpl != nil {
		c.warnPodSecurity(obj, tmpl)
	}
	return nil
}

func podTemplate(obj runtime.Object) *corev1.PodTemplateSpec {
	switch o := obj.(type) {
	case *appsv1.Deployment:
		return &o.Spec.Template
	case *appsv1.StatefulSet:
		return &o.Spec.Template
	case *appsv1.DaemonSet:
		return &o.Spec.Template
	case *batchv1.Job:
		return &o.Spec.Template
	case *batchv1.CronJob:
		return &o.Spec.JobTemplate.Spec.Template
	}
	return nil
}

func (c *Cluster) admitPod(p *corev1.Pod) error {
	sa := p.Spec.ServiceAccountName
	if _, err := c.Store.Get(gvrSAs, p.Namespace, sa); err != nil && p.Annotations[staticAnnotation] == "" {
		return fmt.Errorf("error looking up service account %s/%s: serviceaccount %q not found", p.Namespace, sa, sa)
	}
	if p.Annotations[staticAnnotation] == "" {
		c.mountToken(p)
	}
	// Priority
	if name := p.Spec.PriorityClassName; name != "" {
		o, err := c.Store.Get(gvrPriorityClasses, "", name)
		if err != nil {
			return fmt.Errorf("no PriorityClass with name %s was found", name)
		}
		pc := o.(*schedulingv1.PriorityClass)
		p.Spec.Priority, p.Spec.PreemptionPolicy = &pc.Value, pc.PreemptionPolicy
	} else {
		p.Spec.Priority = ptr.To[int32](0)
		p.Spec.PreemptionPolicy = ptr.To(corev1.PreemptLowerPriority)
		for _, pc := range listTyped[*schedulingv1.PriorityClass](c, gvrPriorityClasses, "") {
			if pc.GlobalDefault {
				p.Spec.PriorityClassName, p.Spec.Priority, p.Spec.PreemptionPolicy = pc.Name, &pc.Value, pc.PreemptionPolicy
			}
		}
	}
	if rc := p.Spec.RuntimeClassName; rc != nil {
		if _, err := c.Store.Get(gvrRuntimeClasses, "", *rc); err != nil {
			return fmt.Errorf("pod rejected: RuntimeClass %q not found", *rc)
		}
	}
	// LimitRanger
	ranges := listTyped[*corev1.LimitRange](c, gvrLimitRanges, p.Namespace)
	var notes []string
	for _, lr := range ranges {
		notes = append(notes, applyLimitDefaults(lr, p)...)
	}
	if len(notes) > 0 {
		metav1.SetMetaDataAnnotation(&p.ObjectMeta, "kubernetes.io/limit-ranger", "LimitRanger plugin set: "+strings.Join(notes, "; "))
	}
	for _, lr := range ranges {
		if err := podWithinLimits(lr, p); err != nil {
			return err
		}
	}
	p.Status.QOSClass = qosClass(&p.Spec)
	return nil
}

// mountToken mirrors the ServiceAccount admission plugin.
func (c *Cluster) mountToken(p *corev1.Pod) {
	auto := true
	if o, err := c.Store.Get(gvrSAs, p.Namespace, p.Spec.ServiceAccountName); err == nil {
		sa := o.(*corev1.ServiceAccount)
		auto = ptr.Deref(sa.AutomountServiceAccountToken, true)
		if len(p.Spec.ImagePullSecrets) == 0 {
			p.Spec.ImagePullSecrets = sa.ImagePullSecrets
		}
	}
	if !ptr.Deref(p.Spec.AutomountServiceAccountToken, auto) {
		return
	}
	for _, v := range p.Spec.Volumes {
		if strings.HasPrefix(v.Name, tokenVolumePrefix) {
			return
		}
	}
	name := tokenVolumePrefix + c.suffix(5)
	used := false
	for _, list := range [][]corev1.Container{p.Spec.InitContainers, p.Spec.Containers} {
		for i := range list {
			if slices.ContainsFunc(list[i].VolumeMounts, func(m corev1.VolumeMount) bool { return m.MountPath == tokenMountPath }) {
				continue
			}
			used = true
			list[i].VolumeMounts = append(list[i].VolumeMounts, corev1.VolumeMount{Name: name, MountPath: tokenMountPath, ReadOnly: true})
		}
	}
	if !used {
		return
	}
	p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		DefaultMode: ptr.To[int32](0o644),
		Sources: []corev1.VolumeProjection{
			{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{ExpirationSeconds: ptr.To[int64](3607), Path: "token"}},
			{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"}, Items: []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}}},
			{DownwardAPI: &corev1.DownwardAPIProjection{Items: []corev1.DownwardAPIVolumeFile{{Path: "namespace", FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.namespace"}}}}},
		},
	}}})
}

const (
	tokenVolumePrefix = "kube-api-access-"
	tokenMountPath    = "/var/run/secrets/kubernetes.io/serviceaccount" //nolint:gosec // a path, not a credential
)

// ---------------------------------------------------------------------------
// Pod Security Admission, evaluated with the upstream policy library

var podSecurity = sync.OnceValue(func() policy.Evaluator {
	e, err := policy.NewEvaluator(policy.DefaultChecks(), nil)
	if err != nil {
		panic(err)
	}
	return e
})

func (c *Cluster) securityPolicy(ns string) psaapi.Policy {
	def := psaapi.Policy{Enforce: psaapi.LevelVersion{Level: psaapi.LevelPrivileged, Version: psaapi.LatestVersion()}}
	def.Warn, def.Audit = def.Enforce, def.Enforce
	o, err := c.Store.Get(gvrNamespaces, "", ns)
	if err != nil {
		return def
	}
	p, _ := psaapi.PolicyToEvaluate(o.(*corev1.Namespace).Labels, def)
	return p
}

func (c *Cluster) enforcePodSecurity(p *corev1.Pod, old runtime.Object) error {
	if old != nil || p.Annotations[staticAnnotation] != "" {
		return nil
	}
	pol := c.securityPolicy(p.Namespace)
	if r := policy.AggregateCheckResults(podSecurity().EvaluatePod(pol.Enforce, &p.ObjectMeta, &p.Spec)); !r.Allowed {
		return fmt.Errorf("violates PodSecurity %q: %s", pol.Enforce.String(), r.ForbiddenDetail())
	}
	if r := policy.AggregateCheckResults(podSecurity().EvaluatePod(pol.Warn, &p.ObjectMeta, &p.Spec)); !r.Allowed {
		c.warn(fmt.Sprintf("would violate PodSecurity %q: %s", pol.Warn.String(), r.ForbiddenDetail()))
	}
	return nil
}

// warnPodSecurity warns about workloads whose pods will be rejected.
func (c *Cluster) warnPodSecurity(obj runtime.Object, t *corev1.PodTemplateSpec) {
	m, _ := meta.Accessor(obj)
	pol := c.securityPolicy(m.GetNamespace())
	lv := pol.Warn
	if psaapi.CompareLevels(lv.Level, pol.Enforce.Level) < 0 {
		lv = pol.Enforce
	}
	if r := policy.AggregateCheckResults(podSecurity().EvaluatePod(lv, &t.ObjectMeta, &t.Spec)); !r.Allowed {
		c.warn(fmt.Sprintf("would violate PodSecurity %q: %s", lv.String(), r.ForbiddenDetail()))
	}
}

// ---------------------------------------------------------------------------
// LimitRanger

func sortedNames(l corev1.ResourceList) []corev1.ResourceName {
	out := make([]corev1.ResourceName, 0, len(l))
	for k := range l {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func applyLimitDefaults(lr *corev1.LimitRange, p *corev1.Pod) []string {
	var notes []string
	for _, item := range lr.Spec.Limits {
		if item.Type != corev1.LimitTypeContainer {
			continue
		}
		for _, group := range []struct {
			kind string
			list []corev1.Container
		}{{"init container", p.Spec.InitContainers}, {"container", p.Spec.Containers}} {
			for i := range group.list {
				ct := &group.list[i]
				fill := func(dst *corev1.ResourceList, def corev1.ResourceList, what string) {
					var set []string
					for _, k := range sortedNames(def) {
						if _, ok := (*dst)[k]; !ok {
							if *dst == nil {
								*dst = corev1.ResourceList{}
							}
							(*dst)[k] = def[k].DeepCopy()
							set = append(set, string(k))
						}
					}
					if len(set) > 0 {
						notes = append(notes, strings.Join(set, ", ")+" "+what+" for "+group.kind+" "+ct.Name)
					}
				}
				fill(&ct.Resources.Requests, item.DefaultRequest, "request")
				fill(&ct.Resources.Limits, item.Default, "limit")
			}
		}
	}
	return notes
}

func withinLimits(item corev1.LimitRangeItem, req, lim corev1.ResourceList) []error {
	var errs []error
	t := item.Type
	for _, k := range sortedNames(item.Min) {
		v := item.Min[k]
		r, okR := req[k]
		l, okL := lim[k]
		switch {
		case !okR:
			errs = append(errs, fmt.Errorf("minimum %s usage per %s is %s.  No request is specified", k, t, v.String()))
		case r.Cmp(v) < 0:
			errs = append(errs, fmt.Errorf("minimum %s usage per %s is %s, but request is %s", k, t, v.String(), r.String()))
		case okL && l.Cmp(v) < 0:
			errs = append(errs, fmt.Errorf("minimum %s usage per %s is %s, but limit is %s", k, t, v.String(), l.String()))
		}
	}
	for _, k := range sortedNames(item.Max) {
		v := item.Max[k]
		r, okR := req[k]
		l, okL := lim[k]
		switch {
		case t == corev1.LimitTypePersistentVolumeClaim:
			if okR && r.Cmp(v) > 0 {
				errs = append(errs, fmt.Errorf("maximum %s usage per %s is %s, but request is %s", k, t, v.String(), r.String()))
			}
		case !okL:
			errs = append(errs, fmt.Errorf("maximum %s usage per %s is %s.  No limit is specified", k, t, v.String()))
		case l.Cmp(v) > 0:
			errs = append(errs, fmt.Errorf("maximum %s usage per %s is %s, but limit is %s", k, t, v.String(), l.String()))
		case okR && r.Cmp(v) > 0:
			errs = append(errs, fmt.Errorf("maximum %s usage per %s is %s, but request is %s", k, t, v.String(), r.String()))
		}
	}
	for _, k := range sortedNames(item.MaxLimitRequestRatio) {
		v := item.MaxLimitRequestRatio[k]
		r, l := req[k], lim[k]
		if r.IsZero() {
			errs = append(errs, fmt.Errorf("%s max limit to request ratio per %s is %s, but no request is specified or request is 0", k, t, v.String()))
		} else if l.IsZero() {
			errs = append(errs, fmt.Errorf("%s max limit to request ratio per %s is %s, but no limit is specified or limit is 0", k, t, v.String()))
		} else if ratio := l.AsApproximateFloat64() / r.AsApproximateFloat64(); ratio > v.AsApproximateFloat64() {
			errs = append(errs, fmt.Errorf("%s max limit to request ratio per %s is %s, but provided ratio is %f", k, t, v.String(), ratio))
		}
	}
	return errs
}

func podWithinLimits(lr *corev1.LimitRange, p *corev1.Pod) error {
	var errs []error
	for _, item := range lr.Spec.Limits {
		switch item.Type {
		case corev1.LimitTypeContainer:
			for _, ct := range append(slices.Clone(p.Spec.Containers), p.Spec.InitContainers...) {
				errs = append(errs, withinLimits(item, ct.Resources.Requests, ct.Resources.Limits)...)
			}
		case corev1.LimitTypePod:
			errs = append(errs, withinLimits(item, sumResources(&p.Spec, false), sumResources(&p.Spec, true))...)
		}
	}
	return utilerrors.NewAggregate(errs)
}

func claimWithinLimits(lr *corev1.LimitRange, pvc *corev1.PersistentVolumeClaim) error {
	var errs []error
	for _, item := range lr.Spec.Limits {
		if item.Type == corev1.LimitTypePersistentVolumeClaim {
			errs = append(errs, withinLimits(item, pvc.Spec.Resources.Requests, nil)...)
		}
	}
	return utilerrors.NewAggregate(errs)
}

// sumResources adds up the requests or limits of all containers; init
// containers count with their maximum.
func sumResources(s *corev1.PodSpec, limits bool) corev1.ResourceList {
	pick := func(ct *corev1.Container) corev1.ResourceList {
		if limits {
			return ct.Resources.Limits
		}
		return ct.Resources.Requests
	}
	out := corev1.ResourceList{}
	for i := range s.Containers {
		for k, v := range pick(&s.Containers[i]) {
			q := out[k]
			q.Add(v)
			out[k] = q
		}
	}
	for i := range s.InitContainers {
		for k, v := range pick(&s.InitContainers[i]) {
			if q := out[k]; v.Cmp(q) > 0 {
				out[k] = v.DeepCopy()
			}
		}
	}
	return out
}

func defaultLimitRange(lr *corev1.LimitRange) {
	for i := range lr.Spec.Limits {
		l := &lr.Spec.Limits[i]
		if l.Type != corev1.LimitTypeContainer {
			continue
		}
		fill := func(dst *corev1.ResourceList, src corev1.ResourceList) {
			for k, v := range src {
				if _, ok := (*dst)[k]; !ok {
					if *dst == nil {
						*dst = corev1.ResourceList{}
					}
					(*dst)[k] = v.DeepCopy()
				}
			}
		}
		fill(&l.Default, l.Max)
		fill(&l.DefaultRequest, l.Default)
		fill(&l.DefaultRequest, l.Min)
	}
}

// ---------------------------------------------------------------------------
// ResourceQuota

var quotaPodResources = map[corev1.ResourceName]struct {
	res    corev1.ResourceName
	limits bool
}{
	corev1.ResourceCPU: {corev1.ResourceCPU, false}, corev1.ResourceMemory: {corev1.ResourceMemory, false},
	corev1.ResourceRequestsCPU: {corev1.ResourceCPU, false}, corev1.ResourceRequestsMemory: {corev1.ResourceMemory, false},
	corev1.ResourceLimitsCPU: {corev1.ResourceCPU, true}, corev1.ResourceLimitsMemory: {corev1.ResourceMemory, true},
	corev1.ResourceRequestsEphemeralStorage: {corev1.ResourceEphemeralStorage, false}, corev1.ResourceLimitsEphemeralStorage: {corev1.ResourceEphemeralStorage, true},
}

// quotaUsage returns what one object consumes of the resources named in hard.
func quotaUsage(res *registry.Resource, obj runtime.Object, hard corev1.ResourceList) corev1.ResourceList {
	out := corev1.ResourceList{}
	one := resource.MustParse("1")
	count := func(name string, q resource.Quantity) {
		if _, ok := hard[corev1.ResourceName(name)]; ok {
			out[corev1.ResourceName(name)] = q
		}
	}
	count("count/"+res.GVR.GroupResource().String(), one)
	switch o := obj.(type) {
	case *corev1.Pod:
		if !activePod(o) {
			return out
		}
		count("pods", one)
		for name, r := range quotaPodResources {
			if sum, ok := sumResources(&o.Spec, r.limits)[r.res]; ok {
				count(string(name), sum)
			}
		}
	case *corev1.PersistentVolumeClaim:
		count("persistentvolumeclaims", one)
		size := o.Spec.Resources.Requests[corev1.ResourceStorage]
		count("requests.storage", size)
		if sc := ptr.Deref(o.Spec.StorageClassName, ""); sc != "" {
			count(sc+".storageclass.storage.k8s.io/requests.storage", size)
			count(sc+".storageclass.storage.k8s.io/persistentvolumeclaims", one)
		}
	case *corev1.Service:
		count("services", one)
		if o.Spec.Type == corev1.ServiceTypeNodePort || o.Spec.Type == corev1.ServiceTypeLoadBalancer {
			count("services.nodeports", *resource.NewQuantity(int64(len(o.Spec.Ports)), resource.DecimalSI))
		}
		if o.Spec.Type == corev1.ServiceTypeLoadBalancer {
			count("services.loadbalancers", one)
		}
	case *corev1.ConfigMap, *corev1.Secret, *corev1.ResourceQuota:
		count(res.GVR.Resource, one)
	}
	return out
}

// quotaApplies evaluates the scopes of a quota for an object.
func quotaApplies(q *corev1.ResourceQuota, obj runtime.Object) bool {
	var reqs []corev1.ScopedResourceSelectorRequirement
	for _, s := range q.Spec.Scopes {
		reqs = append(reqs, corev1.ScopedResourceSelectorRequirement{ScopeName: s, Operator: corev1.ScopeSelectorOpExists})
	}
	if q.Spec.ScopeSelector != nil {
		reqs = append(reqs, q.Spec.ScopeSelector.MatchExpressions...)
	}
	if len(reqs) == 0 {
		return true
	}
	p, ok := obj.(*corev1.Pod)
	if !ok {
		return false
	}
	for _, r := range reqs {
		match := false
		switch r.ScopeName {
		case corev1.ResourceQuotaScopeBestEffort:
			match = qosClass(&p.Spec) == corev1.PodQOSBestEffort
		case corev1.ResourceQuotaScopeNotBestEffort:
			match = qosClass(&p.Spec) != corev1.PodQOSBestEffort
		case corev1.ResourceQuotaScopeTerminating:
			match = p.Spec.ActiveDeadlineSeconds != nil
		case corev1.ResourceQuotaScopeNotTerminating:
			match = p.Spec.ActiveDeadlineSeconds == nil
		case corev1.ResourceQuotaScopePriorityClass:
			in := slices.Contains(r.Values, p.Spec.PriorityClassName)
			match = r.Operator == corev1.ScopeSelectorOpIn && in || r.Operator == corev1.ScopeSelectorOpNotIn && !in ||
				r.Operator == corev1.ScopeSelectorOpExists && p.Spec.PriorityClassName != "" || r.Operator == corev1.ScopeSelectorOpDoesNotExist && p.Spec.PriorityClassName == ""
		}
		if !match {
			return false
		}
	}
	return true
}

func prettyResources(l corev1.ResourceList) string {
	var parts []string
	for _, k := range sortedNames(l) {
		q := l[k]
		parts = append(parts, string(k)+"="+q.String())
	}
	return strings.Join(parts, ",")
}

// checkQuota rejects objects that exceed a ResourceQuota of their namespace.
func (c *Cluster) checkQuota(res *registry.Resource, obj runtime.Object) error {
	m, _ := meta.Accessor(obj)
	if !res.Namespaced || res.Kind == "Event" {
		return nil
	}
	if _, err := c.Store.Get(res.GVR, m.GetNamespace(), m.GetName()); err == nil {
		return nil // AlreadyExists is reported instead
	}
	for _, q := range listTyped[*corev1.ResourceQuota](c, gvrQuotas, m.GetNamespace()) {
		if !quotaApplies(q, obj) {
			continue
		}
		if p, ok := obj.(*corev1.Pod); ok {
			if missing := missingForQuota(q.Spec.Hard, p); missing != "" {
				return apierrors.NewForbidden(res.GVR.GroupResource(), m.GetName(), fmt.Errorf("failed quota: %s: must specify %s", q.Name, missing))
			}
		}
		used := c.quotaUsed(q)
		over, overUsed, overHard := corev1.ResourceList{}, corev1.ResourceList{}, corev1.ResourceList{}
		for k, v := range quotaUsage(res, obj, q.Spec.Hard) {
			sum := used[k].DeepCopy()
			sum.Add(v)
			if h := q.Spec.Hard[k]; v.Sign() > 0 && sum.Cmp(h) > 0 {
				over[k], overUsed[k], overHard[k] = v, used[k], h
			}
		}
		if len(over) > 0 {
			return apierrors.NewForbidden(res.GVR.GroupResource(), m.GetName(), fmt.Errorf("exceeded quota: %s, requested: %s, used: %s, limited: %s",
				q.Name, prettyResources(over), prettyResources(overUsed), prettyResources(overHard)))
		}
	}
	return nil
}

func missingForQuota(hard corev1.ResourceList, p *corev1.Pod) string {
	var parts []string
	for _, k := range sortedNames(hard) {
		r, ok := quotaPodResources[k]
		if !ok || r.res == corev1.ResourceEphemeralStorage {
			continue
		}
		var names []string
		for _, ct := range append(slices.Clone(p.Spec.Containers), p.Spec.InitContainers...) {
			l := ct.Resources.Requests
			if r.limits {
				l = ct.Resources.Limits
			}
			if _, ok := l[r.res]; !ok {
				names = append(names, ct.Name)
			}
		}
		if len(names) > 0 {
			sort.Strings(names)
			parts = append(parts, string(k)+" for: "+strings.Join(names, ","))
		}
	}
	return strings.Join(parts, "; ")
}

func (c *Cluster) quotaUsed(q *corev1.ResourceQuota) corev1.ResourceList {
	used := corev1.ResourceList{}
	for k := range q.Spec.Hard {
		used[k] = resource.MustParse("0")
	}
	for _, r := range c.Resources() {
		if !r.Namespaced || r.Virtual || r.Kind == "Event" || r.Storage != nil {
			continue
		}
		objs, _ := c.Store.List(r.GVR, q.Namespace)
		for _, o := range objs {
			if !quotaApplies(q, o) {
				continue
			}
			for k, v := range quotaUsage(r, o, q.Spec.Hard) {
				sum := used[k]
				sum.Add(v)
				used[k] = sum
			}
		}
	}
	return used
}

func (c *Cluster) syncQuotas() {
	for _, q := range listTyped[*corev1.ResourceQuota](c, gvrQuotas, "") {
		q.Status = corev1.ResourceQuotaStatus{Hard: q.Spec.Hard, Used: c.quotaUsed(q)}
		_, _ = c.Store.Update(gvrQuotas, q)
	}
}

func percent(part, whole float64) int32 {
	if whole <= 0 {
		return 0
	}
	return int32(math.Round(part / whole * 100))
}
