package sim

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/diff"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"

	"github.com/itdrills/kubedrill/internal/registry"
)

// setDefaults applies the subset of API server defaulting relevant for the
// simulation and for realistic `kubectl get -o yaml` output.
func (c *Cluster) setDefaults(res *registry.Resource, obj runtime.Object) {
	switch o := obj.(type) {
	case *corev1.Pod:
		defaultPodSpec(&o.Spec)
		addDefaultTolerations(&o.Spec)
		if o.Status.Phase == "" {
			o.Status.Phase = corev1.PodPending
		}
		if o.Status.QOSClass == "" {
			o.Status.QOSClass = qosClass(&o.Spec)
		}
	case *appsv1.Deployment:
		if o.Spec.Replicas == nil {
			o.Spec.Replicas = ptr.To[int32](1)
		}
		if o.Spec.Strategy.Type == "" {
			o.Spec.Strategy.Type = appsv1.RollingUpdateDeploymentStrategyType
		}
		if o.Spec.Strategy.Type == appsv1.RollingUpdateDeploymentStrategyType {
			if o.Spec.Strategy.RollingUpdate == nil {
				o.Spec.Strategy.RollingUpdate = &appsv1.RollingUpdateDeployment{}
			}
			if o.Spec.Strategy.RollingUpdate.MaxSurge == nil {
				v := intstr.FromString("25%")
				o.Spec.Strategy.RollingUpdate.MaxSurge = &v
			}
			if o.Spec.Strategy.RollingUpdate.MaxUnavailable == nil {
				v := intstr.FromString("25%")
				o.Spec.Strategy.RollingUpdate.MaxUnavailable = &v
			}
		}
		if o.Spec.RevisionHistoryLimit == nil {
			o.Spec.RevisionHistoryLimit = ptr.To[int32](10)
		}
		if o.Spec.ProgressDeadlineSeconds == nil {
			o.Spec.ProgressDeadlineSeconds = ptr.To[int32](600)
		}
		defaultPodSpec(&o.Spec.Template.Spec)
	case *corev1.ReplicationController:
		if o.Spec.Replicas == nil {
			o.Spec.Replicas = ptr.To[int32](1)
		}
		if o.Spec.Template != nil {
			defaultPodSpec(&o.Spec.Template.Spec)
			if len(o.Spec.Selector) == 0 {
				o.Spec.Selector = maps.Clone(o.Spec.Template.Labels)
			}
			if len(o.Labels) == 0 {
				o.Labels = maps.Clone(o.Spec.Template.Labels)
			}
		}
	case *appsv1.ReplicaSet:
		if o.Spec.Replicas == nil {
			o.Spec.Replicas = ptr.To[int32](1)
		}
		defaultPodSpec(&o.Spec.Template.Spec)
	case *corev1.Service:
		if o.Spec.Type == "" {
			o.Spec.Type = corev1.ServiceTypeClusterIP
		}
		if o.Spec.SessionAffinity == "" {
			o.Spec.SessionAffinity = corev1.ServiceAffinityNone
		}
		if o.Spec.InternalTrafficPolicy == nil {
			p := corev1.ServiceInternalTrafficPolicyCluster
			o.Spec.InternalTrafficPolicy = &p
		}
		for i := range o.Spec.Ports {
			p := &o.Spec.Ports[i]
			if p.Protocol == "" {
				p.Protocol = corev1.ProtocolTCP
			}
			if p.TargetPort.Type == intstr.Int && p.TargetPort.IntVal == 0 && p.TargetPort.StrVal == "" {
				p.TargetPort = intstr.FromInt32(p.Port)
			}
		}
		if (o.Spec.Type == corev1.ServiceTypeNodePort || o.Spec.Type == corev1.ServiceTypeLoadBalancer) && o.Spec.ExternalTrafficPolicy == "" {
			o.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster
		}
	case *corev1.Namespace:
		if o.Labels == nil {
			o.Labels = map[string]string{}
		}
		o.Labels["kubernetes.io/metadata.name"] = o.Name
		if len(o.Spec.Finalizers) == 0 {
			o.Spec.Finalizers = []corev1.FinalizerName{corev1.FinalizerKubernetes}
		}
		o.Status.Phase = corev1.NamespaceActive
	case *corev1.Secret:
		if o.Type == "" {
			o.Type = corev1.SecretTypeOpaque
		}
		for k, v := range o.StringData {
			if o.Data == nil {
				o.Data = map[string][]byte{}
			}
			o.Data[k] = []byte(v)
		}
		o.StringData = nil
	default:
		c.defaultKind(res, obj)
	}
}

func defaultPodSpec(s *corev1.PodSpec) {
	if s.RestartPolicy == "" {
		s.RestartPolicy = corev1.RestartPolicyAlways
	}
	if s.DNSPolicy == "" {
		s.DNSPolicy = corev1.DNSClusterFirst
	}
	if s.SchedulerName == "" {
		s.SchedulerName = corev1.DefaultSchedulerName
	}
	if s.TerminationGracePeriodSeconds == nil {
		s.TerminationGracePeriodSeconds = ptr.To[int64](30)
	}
	if s.SecurityContext == nil {
		s.SecurityContext = &corev1.PodSecurityContext{}
	}
	if s.ServiceAccountName == "" {
		s.ServiceAccountName = "default"
	}
	for i := range s.Containers {
		defaultContainer(&s.Containers[i])
	}
	for i := range s.InitContainers {
		defaultContainer(&s.InitContainers[i])
	}
	for i := range s.EphemeralContainers {
		ct := corev1.Container(s.EphemeralContainers[i].EphemeralContainerCommon)
		defaultContainer(&ct)
		s.EphemeralContainers[i].EphemeralContainerCommon = corev1.EphemeralContainerCommon(ct)
	}
	if s.EnableServiceLinks == nil {
		s.EnableServiceLinks = ptr.To(true)
	}
	s.DeprecatedServiceAccount = s.ServiceAccountName
	for i := range s.Volumes {
		v := &s.Volumes[i]
		if v.HostPath != nil && v.HostPath.Type == nil {
			v.HostPath.Type = ptr.To(corev1.HostPathUnset)
		}
		if v.Projected != nil && v.Projected.DefaultMode == nil {
			v.Projected.DefaultMode = ptr.To[int32](0o644)
		}
		if v.DownwardAPI != nil && v.DownwardAPI.DefaultMode == nil {
			v.DownwardAPI.DefaultMode = ptr.To[int32](0o644)
		}
		if v.ConfigMap != nil && v.ConfigMap.DefaultMode == nil {
			v.ConfigMap.DefaultMode = ptr.To[int32](0o644)
		}
		if v.Secret != nil && v.Secret.DefaultMode == nil {
			v.Secret.DefaultMode = ptr.To[int32](0o644)
		}
	}
}

func defaultContainer(ct *corev1.Container) {
	// Limits without requests become the requests.
	for k, v := range ct.Resources.Limits {
		if _, ok := ct.Resources.Requests[k]; !ok {
			if ct.Resources.Requests == nil {
				ct.Resources.Requests = corev1.ResourceList{}
			}
			ct.Resources.Requests[k] = v.DeepCopy()
		}
	}
	for i := range ct.Env {
		if v := ct.Env[i].ValueFrom; v != nil && v.FieldRef != nil && v.FieldRef.APIVersion == "" {
			v.FieldRef.APIVersion = "v1"
		}
	}
	if ct.TerminationMessagePath == "" {
		ct.TerminationMessagePath = corev1.TerminationMessagePathDefault
	}
	if ct.TerminationMessagePolicy == "" {
		ct.TerminationMessagePolicy = corev1.TerminationMessageReadFile
	}
	if ct.ImagePullPolicy == "" {
		ref := ParseImage(ct.Image)
		if ref.Tag == "latest" && ref.Digest == "" {
			ct.ImagePullPolicy = corev1.PullAlways
		} else {
			ct.ImagePullPolicy = corev1.PullIfNotPresent
		}
	}
	for i := range ct.Ports {
		if ct.Ports[i].Protocol == "" {
			ct.Ports[i].Protocol = corev1.ProtocolTCP
		}
	}
	for _, p := range []*corev1.Probe{ct.ReadinessProbe, ct.LivenessProbe, ct.StartupProbe} {
		if p == nil {
			continue
		}
		if p.TimeoutSeconds == 0 {
			p.TimeoutSeconds = 1
		}
		if p.PeriodSeconds == 0 {
			p.PeriodSeconds = 10
		}
		if p.SuccessThreshold == 0 {
			p.SuccessThreshold = 1
		}
		if p.FailureThreshold == 0 {
			p.FailureThreshold = 3
		}
		if p.HTTPGet != nil {
			if p.HTTPGet.Scheme == "" {
				p.HTTPGet.Scheme = corev1.URISchemeHTTP
			}
			if p.HTTPGet.Path == "" {
				p.HTTPGet.Path = "/"
			}
		}
	}
}

func qosClass(s *corev1.PodSpec) corev1.PodQOSClass {
	anyReq, allGuaranteed := false, true
	for _, ct := range s.Containers {
		if len(ct.Resources.Requests) > 0 || len(ct.Resources.Limits) > 0 {
			anyReq = true
		}
		for _, r := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			l, okL := ct.Resources.Limits[r]
			q, okQ := ct.Resources.Requests[r]
			if !okL || (okQ && q.Cmp(l) != 0) {
				allGuaranteed = false
			}
		}
	}
	switch {
	case !anyReq:
		return corev1.PodQOSBestEffort
	case allGuaranteed:
		return corev1.PodQOSGuaranteed
	default:
		return corev1.PodQOSBurstable
	}
}

// validate implements a pragmatic subset of API validation with error
// messages formatted like the real API server.
func (c *Cluster) validate(res *registry.Resource, obj, old runtime.Object) error {
	m, _ := meta.Accessor(obj)
	var errs field.ErrorList
	if m.GetName() == "" {
		errs = append(errs, field.Required(field.NewPath("metadata", "name"), "name or generateName is required"))
	} else {
		var msgs []string
		switch res.Kind {
		case "Namespace", "Service":
			msgs = validation.IsDNS1123Label(m.GetName())
		case "Event", "Role", "ClusterRole", "RoleBinding", "ClusterRoleBinding":
			// RBAC names may contain ':', events are named by controllers.
		default:
			msgs = validation.IsDNS1123Subdomain(m.GetName())
		}
		for _, msg := range msgs {
			errs = append(errs, field.Invalid(field.NewPath("metadata", "name"), m.GetName(), msg))
		}
	}
	for k, v := range m.GetLabels() {
		for _, msg := range validation.IsQualifiedName(k) {
			errs = append(errs, field.Invalid(field.NewPath("metadata", "labels"), k, msg))
		}
		for _, msg := range validation.IsValidLabelValue(v) {
			errs = append(errs, field.Invalid(field.NewPath("metadata", "labels"), v, msg))
		}
	}
	switch o := obj.(type) {
	case *corev1.Pod:
		errs = append(errs, validatePodSpec(&o.Spec, field.NewPath("spec"))...)
		if oldPod, ok := old.(*corev1.Pod); ok {
			errs = append(errs, validatePodUpdate(o, oldPod)...)
		}
	case *appsv1.Deployment:
		errs = append(errs, validateSelectorTemplate(o.Spec.Selector, o.Spec.Template.Labels)...)
		errs = append(errs, validatePodSpec(&o.Spec.Template.Spec, field.NewPath("spec", "template", "spec"))...)
		if o.Spec.Replicas != nil && *o.Spec.Replicas < 0 {
			errs = append(errs, field.Invalid(field.NewPath("spec", "replicas"), *o.Spec.Replicas, "must be greater than or equal to 0"))
		}
		if od, ok := old.(*appsv1.Deployment); ok && !reflect.DeepEqual(od.Spec.Selector, o.Spec.Selector) {
			errs = append(errs, field.Invalid(field.NewPath("spec", "selector"), o.Spec.Selector, "field is immutable"))
		}
	case *corev1.ReplicationController:
		if o.Spec.Template == nil {
			errs = append(errs, field.Required(field.NewPath("spec", "template"), ""))
			break
		}
		errs = append(errs, validateSelectorTemplate(&metav1.LabelSelector{MatchLabels: o.Spec.Selector}, o.Spec.Template.Labels)...)
		errs = append(errs, validatePodSpec(&o.Spec.Template.Spec, field.NewPath("spec", "template", "spec"))...)
	case *appsv1.ReplicaSet:
		errs = append(errs, validateSelectorTemplate(o.Spec.Selector, o.Spec.Template.Labels)...)
		errs = append(errs, validatePodSpec(&o.Spec.Template.Spec, field.NewPath("spec", "template", "spec"))...)
	case *corev1.Service:
		if len(o.Spec.Ports) == 0 && o.Spec.ClusterIP != corev1.ClusterIPNone && o.Spec.Type != corev1.ServiceTypeExternalName {
			errs = append(errs, field.Required(field.NewPath("spec", "ports"), ""))
		}
		switch o.Spec.Type {
		case corev1.ServiceTypeClusterIP, corev1.ServiceTypeNodePort, corev1.ServiceTypeLoadBalancer:
		case corev1.ServiceTypeExternalName:
			if o.Spec.ExternalName == "" {
				errs = append(errs, field.Required(field.NewPath("spec", "externalName"), ""))
			}
		default:
			errs = append(errs, field.NotSupported(field.NewPath("spec", "type"), o.Spec.Type, []string{"ClusterIP", "ExternalName", "LoadBalancer", "NodePort"}))
		}
		for i, p := range o.Spec.Ports {
			if p.NodePort != 0 {
				np := field.NewPath("spec", "ports").Index(i).Child("nodePort")
				switch {
				case o.Spec.Type != corev1.ServiceTypeNodePort && o.Spec.Type != corev1.ServiceTypeLoadBalancer:
					if old == nil {
						errs = append(errs, field.Forbidden(np, "may not be used when `type` is '"+string(o.Spec.Type)+"'"))
					}
				case p.NodePort < 30000 || p.NodePort > 32767:
					errs = append(errs, field.Invalid(np, p.NodePort, "provided port is not in the valid range. The range of valid ports is 30000-32767"))
				case c.nodePortUsed(o, p.NodePort, p.Protocol):
					errs = append(errs, field.Invalid(np, p.NodePort, "provided port is already allocated"))
				}
			}
			if p.Port < 1 || p.Port > 65535 {
				errs = append(errs, field.Invalid(field.NewPath("spec", "ports").Index(i).Child("port"), p.Port, "must be between 1 and 65535, inclusive"))
			}
			if len(o.Spec.Ports) > 1 && p.Name == "" {
				errs = append(errs, field.Required(field.NewPath("spec", "ports").Index(i).Child("name"), ""))
			}
		}
		if os, ok := old.(*corev1.Service); ok && os.Spec.ClusterIP != "" && o.Spec.ClusterIP != "" && os.Spec.ClusterIP != o.Spec.ClusterIP {
			errs = append(errs, field.Invalid(field.NewPath("spec", "clusterIPs").Index(0), o.Spec.ClusterIP, "may not change once set"))
		}
	case *networkingv1.Ingress:
		errs = append(errs, validateIngress(o)...)
	case *networkingv1.IngressClass:
		oldIC, _ := old.(*networkingv1.IngressClass)
		errs = append(errs, validateIngressClass(o, oldIC)...)
	case *corev1.ConfigMap:
		if was, ok := old.(*corev1.ConfigMap); ok && ptr.Deref(was.Immutable, false) {
			if !ptr.Deref(o.Immutable, false) {
				errs = append(errs, field.Forbidden(field.NewPath("immutable"), "field is immutable when `immutable` is set"))
			}
			if !reflect.DeepEqual(o.Data, was.Data) {
				errs = append(errs, field.Forbidden(field.NewPath("data"), "field is immutable when `immutable` is set"))
			}
		}
		for k := range o.Data {
			for _, msg := range validation.IsConfigMapKey(k) {
				errs = append(errs, field.Invalid(field.NewPath("data").Key(k), k, msg))
			}
		}
	case *corev1.Secret:
		if was, ok := old.(*corev1.Secret); ok {
			if was.Type != o.Type {
				errs = append(errs, field.Invalid(field.NewPath("type"), o.Type, "field is immutable"))
			}
			if ptr.Deref(was.Immutable, false) {
				if !ptr.Deref(o.Immutable, false) {
					errs = append(errs, field.Forbidden(field.NewPath("immutable"), "field is immutable when `immutable` is set"))
				}
				if !reflect.DeepEqual(o.Data, was.Data) {
					errs = append(errs, field.Forbidden(field.NewPath("data"), "field is immutable when `immutable` is set"))
				}
			}
		}
		for k := range o.Data {
			for _, msg := range validation.IsConfigMapKey(k) {
				errs = append(errs, field.Invalid(field.NewPath("data").Key(k), k, msg))
			}
		}
	default:
		errs = append(errs, c.validateKind(res, obj, old)...)
	}
	if len(errs) > 0 {
		return apierrors.NewInvalid(res.GVK().GroupKind(), m.GetName(), errs)
	}
	return nil
}

func validateSelectorTemplate(sel *metav1.LabelSelector, labels map[string]string) field.ErrorList {
	var errs field.ErrorList
	if sel == nil || (len(sel.MatchLabels) == 0 && len(sel.MatchExpressions) == 0) {
		return append(errs, field.Required(field.NewPath("spec", "selector"), ""))
	}
	s, err := metav1.LabelSelectorAsSelector(sel)
	if err != nil {
		return append(errs, field.Invalid(field.NewPath("spec", "selector"), sel, err.Error()))
	}
	if !s.Matches(labelsSet(labels)) {
		errs = append(errs, field.Invalid(field.NewPath("spec", "template", "metadata", "labels"), labels, "`selector` does not match template `labels`"))
	}
	return errs
}

func validatePodSpec(s *corev1.PodSpec, p *field.Path) field.ErrorList {
	var errs field.ErrorList
	if len(s.Containers) == 0 {
		errs = append(errs, field.Required(p.Child("containers"), ""))
	}
	volumes, verrs := validateVolumes(s, p)
	errs = append(errs, verrs...)
	switch s.RestartPolicy {
	case corev1.RestartPolicyAlways, corev1.RestartPolicyOnFailure, corev1.RestartPolicyNever:
	default:
		errs = append(errs, field.NotSupported(p.Child("restartPolicy"), s.RestartPolicy, []string{"Always", "OnFailure", "Never"}))
	}
	for i, t := range s.Tolerations {
		tp := p.Child("tolerations").Index(i)
		if t.Key == "" && t.Operator != corev1.TolerationOpExists {
			errs = append(errs, field.Invalid(tp.Child("operator"), t.Operator, "operator must be Exists when `key` is empty, which means \"match all values and all keys\""))
		}
		if t.Operator == corev1.TolerationOpExists && t.Value != "" {
			errs = append(errs, field.Invalid(tp.Child("operator"), t, "value must be empty when `operator` is 'Exists'"))
		}
		switch t.Effect {
		case "", corev1.TaintEffectNoSchedule, corev1.TaintEffectPreferNoSchedule, corev1.TaintEffectNoExecute:
		default:
			errs = append(errs, field.NotSupported(tp.Child("effect"), t.Effect, []string{"NoSchedule", "PreferNoSchedule", "NoExecute"}))
		}
	}
	names := map[string]bool{}
	for i := range s.InitContainers {
		ct := &s.InitContainers[i]
		ip := p.Child("initContainers").Index(i)
		if ct.Name == "" {
			errs = append(errs, field.Required(ip.Child("name"), ""))
		} else if names[ct.Name] {
			errs = append(errs, field.Duplicate(ip.Child("name"), ct.Name))
		}
		names[ct.Name] = true
		if strings.TrimSpace(ct.Image) == "" {
			errs = append(errs, field.Required(ip.Child("image"), ""))
		}
		errs = append(errs, validateContainerExtras(ct, volumes, ip)...)
		if !isSidecar(ct) {
			for name, pr := range map[string]*corev1.Probe{"livenessProbe": ct.LivenessProbe, "readinessProbe": ct.ReadinessProbe, "startupProbe": ct.StartupProbe} {
				if pr != nil {
					errs = append(errs, field.Forbidden(ip.Child(name), "may not be set for init containers without restartPolicy=Always"))
				}
			}
		}
	}
	for i, ct := range s.Containers {
		cp := p.Child("containers").Index(i)
		if ct.Name == "" {
			errs = append(errs, field.Required(cp.Child("name"), ""))
		} else {
			for _, msg := range validation.IsDNS1123Label(ct.Name) {
				errs = append(errs, field.Invalid(cp.Child("name"), ct.Name, msg))
			}
			if names[ct.Name] {
				errs = append(errs, field.Duplicate(cp.Child("name"), ct.Name))
			}
			names[ct.Name] = true
		}
		if strings.TrimSpace(ct.Image) == "" {
			errs = append(errs, field.Required(cp.Child("image"), ""))
		}
		for j, port := range ct.Ports {
			if port.ContainerPort < 1 || port.ContainerPort > 65535 {
				errs = append(errs, field.Invalid(cp.Child("ports").Index(j).Child("containerPort"), port.ContainerPort, "must be between 1 and 65535, inclusive"))
			}
		}
		errs = append(errs, validateContainerExtras(&ct, volumes, cp)...)
		for rn, q := range ct.Resources.Requests {
			if l, ok := ct.Resources.Limits[rn]; ok && q.Cmp(l) > 0 {
				errs = append(errs, field.Invalid(cp.Child("resources", "requests"), q.String(), fmt.Sprintf("must be less than or equal to %s limit of %s", rn, l.String())))
			}
		}
	}
	return errs
}

// validatePodUpdate mirrors the API server rule that most pod spec fields are
// immutable.
func validatePodUpdate(newPod, oldPod *corev1.Pod) field.ErrorList {
	a := oldPod.Spec.DeepCopy()
	b := newPod.Spec.DeepCopy()
	for i := range b.Containers {
		if i < len(a.Containers) {
			a.Containers[i].Image = b.Containers[i].Image
		}
	}
	for i := range b.InitContainers {
		if i < len(a.InitContainers) {
			a.InitContainers[i].Image = b.InitContainers[i].Image
		}
	}
	a.ActiveDeadlineSeconds = b.ActiveDeadlineSeconds
	a.EphemeralContainers = b.EphemeralContainers
	if len(a.SchedulingGates) > 0 {
		a.SchedulingGates, a.NodeSelector, a.Affinity = b.SchedulingGates, b.NodeSelector, b.Affinity
	}
	a.Tolerations = b.Tolerations
	a.TerminationGracePeriodSeconds = b.TerminationGracePeriodSeconds
	if a.NodeName == "" {
		a.NodeName = b.NodeName
	}
	if reflect.DeepEqual(a, b) || equalJSON(a, b) {
		return nil
	}
	return field.ErrorList{field.Forbidden(field.NewPath("spec"),
		"pod updates may not change fields other than `spec.containers[*].image`,`spec.initContainers[*].image`,`spec.activeDeadlineSeconds`,`spec.tolerations` (only additions to existing tolerations),`spec.terminationGracePeriodSeconds` (allow it to be set to 1 if it was previously negative)\n"+podSpecDiff(a, b))}
}

// podSpecDiff shows what differs, like the message of the API server.
func podSpecDiff(a, b *corev1.PodSpec) string {
	return strings.TrimRight(diff.Diff(a, b), "\n")
}

// nodePortUsed reports whether another service owns a node port.
func (c *Cluster) nodePortUsed(svc *corev1.Service, port int32, proto corev1.Protocol) bool {
	for _, o := range listTyped[*corev1.Service](c, gvrServices, "") {
		if o.Name == svc.Name && o.Namespace == svc.Namespace {
			continue
		}
		for _, p := range o.Spec.Ports {
			if p.NodePort == port && p.Protocol == proto {
				return true
			}
		}
	}
	return false
}

func (c *Cluster) clusterIPUsed(ip string) bool {
	return slices.ContainsFunc(listTyped[*corev1.Service](c, gvrServices, ""), func(s *corev1.Service) bool { return s.Spec.ClusterIP == ip })
}

// keepAllocated carries cluster IP and node ports over when an update leaves
// them out, as "kubectl replace" does.
func keepAllocated(svc, old *corev1.Service) {
	if svc.Spec.ClusterIP == "" && svc.Spec.Type != corev1.ServiceTypeExternalName {
		svc.Spec.ClusterIP = old.Spec.ClusterIP
	}
	for i := range svc.Spec.Ports {
		for _, p := range old.Spec.Ports {
			if svc.Spec.Ports[i].NodePort == 0 && p.Port == svc.Spec.Ports[i].Port && p.Protocol == svc.Spec.Ports[i].Protocol && (svc.Spec.Type == corev1.ServiceTypeNodePort || svc.Spec.Type == corev1.ServiceTypeLoadBalancer) {
				svc.Spec.Ports[i].NodePort = p.NodePort
			}
		}
	}
}

// allocate assigns cluster IPs and node ports to services.
func (c *Cluster) allocate(res *registry.Resource, obj runtime.Object) {
	svc, ok := obj.(*corev1.Service)
	if !ok {
		return
	}
	if svc.Spec.Type != corev1.ServiceTypeExternalName {
		if svc.Spec.ClusterIP == "" {
			for svc.Spec.ClusterIP == "" || c.clusterIPUsed(svc.Spec.ClusterIP) {
				n := c.st.NextSvcIP
				c.st.NextSvcIP++
				svc.Spec.ClusterIP = fmt.Sprintf("10.96.%d.%d", n/250, n%250+1)
			}
			c.setAuto("Service", svc, "clusterIP")
		}
		svc.Spec.ClusterIPs = []string{svc.Spec.ClusterIP}
		svc.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
		svc.Spec.IPFamilyPolicy = ptr.To(corev1.IPFamilyPolicySingleStack)
	} else {
		svc.Spec.ClusterIP, svc.Spec.ClusterIPs, svc.Spec.IPFamilies, svc.Spec.IPFamilyPolicy = "", nil, nil, nil
	}
	if svc.Spec.Type == corev1.ServiceTypeNodePort || svc.Spec.Type == corev1.ServiceTypeLoadBalancer {
		for i := range svc.Spec.Ports {
			p := &svc.Spec.Ports[i]
			if p.NodePort == 0 {
				for c.nodePortUsed(svc, c.st.NextPort, p.Protocol) {
					c.st.NextPort++
				}
				p.NodePort = c.st.NextPort
				c.st.NextPort++
				c.setAuto("Service", svc, fmt.Sprintf("nodePort/%d=%d", p.Port, p.NodePort))
			}
		}
	} else {
		for i := range svc.Spec.Ports {
			svc.Spec.Ports[i].NodePort = 0
		}
		svc.Spec.ExternalTrafficPolicy = ""
	}
	if svc.Spec.Type == corev1.ServiceTypeLoadBalancer {
		// No cloud provider: the external IP stays <pending>, as on bare metal.
		svc.Status.LoadBalancer = corev1.LoadBalancerStatus{}
	}
}

// addDefaultTolerations mirrors the DefaultTolerationSeconds admission plugin.
func addDefaultTolerations(s *corev1.PodSpec) {
	for _, key := range []string{"node.kubernetes.io/not-ready", "node.kubernetes.io/unreachable"} {
		found := false
		for _, t := range s.Tolerations {
			if t.Key == key || (t.Key == "" && t.Operator == corev1.TolerationOpExists) {
				found = true
			}
		}
		if !found {
			s.Tolerations = append(s.Tolerations, corev1.Toleration{Key: key, Operator: corev1.TolerationOpExists,
				Effect: corev1.TaintEffectNoExecute, TolerationSeconds: ptr.To[int64](300)})
		}
	}
}
