package sim

import (
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"

	"github.com/itdrills/kubedrill/internal/registry"
)

// highestUserPriority is the largest value of a user defined PriorityClass.
const highestUserPriority = 1000000000

// defaultKind applies API server defaulting for kinds beyond the core set.
func (c *Cluster) defaultKind(r *registry.Resource, obj runtime.Object) {
	switch o := obj.(type) {
	case *appsv1.StatefulSet:
		s := &o.Spec
		if s.Replicas == nil {
			s.Replicas = ptr.To[int32](1)
		}
		if s.RevisionHistoryLimit == nil {
			s.RevisionHistoryLimit = ptr.To[int32](10)
		}
		if s.PodManagementPolicy == "" {
			s.PodManagementPolicy = appsv1.OrderedReadyPodManagement
		}
		if s.UpdateStrategy.Type == "" {
			s.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
		}
		if s.UpdateStrategy.Type == appsv1.RollingUpdateStatefulSetStrategyType {
			if s.UpdateStrategy.RollingUpdate == nil {
				s.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{}
			}
			if s.UpdateStrategy.RollingUpdate.Partition == nil {
				s.UpdateStrategy.RollingUpdate.Partition = ptr.To[int32](0)
			}
		}
		if s.PersistentVolumeClaimRetentionPolicy == nil {
			s.PersistentVolumeClaimRetentionPolicy = &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{WhenDeleted: appsv1.RetainPersistentVolumeClaimRetentionPolicyType, WhenScaled: appsv1.RetainPersistentVolumeClaimRetentionPolicyType}
		}
		for i := range s.VolumeClaimTemplates {
			t := &s.VolumeClaimTemplates[i]
			t.APIVersion, t.Kind = "v1", "PersistentVolumeClaim"
			defaultClaim(t)
			t.Status.Phase = corev1.ClaimPending
		}
		defaultPodSpec(&s.Template.Spec)
	case *appsv1.DaemonSet:
		s := &o.Spec
		if s.RevisionHistoryLimit == nil {
			s.RevisionHistoryLimit = ptr.To[int32](10)
		}
		if s.UpdateStrategy.Type == "" {
			s.UpdateStrategy.Type = appsv1.RollingUpdateDaemonSetStrategyType
		}
		if s.UpdateStrategy.Type == appsv1.RollingUpdateDaemonSetStrategyType {
			if s.UpdateStrategy.RollingUpdate == nil {
				s.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateDaemonSet{}
			}
			if s.UpdateStrategy.RollingUpdate.MaxUnavailable == nil {
				s.UpdateStrategy.RollingUpdate.MaxUnavailable = ptr.To(intstr.FromInt32(1))
			}
			if s.UpdateStrategy.RollingUpdate.MaxSurge == nil {
				s.UpdateStrategy.RollingUpdate.MaxSurge = ptr.To(intstr.FromInt32(0))
			}
		}
		defaultPodSpec(&s.Template.Spec)
	case *batchv1.Job:
		c.defaultJob(o)
	case *batchv1.CronJob:
		s := &o.Spec
		if s.ConcurrencyPolicy == "" {
			s.ConcurrencyPolicy = batchv1.AllowConcurrent
		}
		if s.Suspend == nil {
			s.Suspend = ptr.To(false)
		}
		if s.SuccessfulJobsHistoryLimit == nil {
			s.SuccessfulJobsHistoryLimit = ptr.To[int32](3)
		}
		if s.FailedJobsHistoryLimit == nil {
			s.FailedJobsHistoryLimit = ptr.To[int32](1)
		}
		defaultPodSpec(&s.JobTemplate.Spec.Template.Spec)
	case *corev1.PersistentVolumeClaim:
		defaultClaim(o)
		if o.Status.Phase == "" {
			o.Status.Phase = corev1.ClaimPending
		}
	case *corev1.PersistentVolume:
		if o.Spec.PersistentVolumeReclaimPolicy == "" {
			o.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
		}
		if o.Spec.VolumeMode == nil {
			o.Spec.VolumeMode = ptr.To(corev1.PersistentVolumeFilesystem)
		}
		if o.Spec.HostPath != nil && o.Spec.HostPath.Type == nil {
			o.Spec.HostPath.Type = ptr.To(corev1.HostPathUnset)
		}
		if o.Status.Phase == "" {
			o.Status.Phase = corev1.VolumePending
		}
	case *storagev1.StorageClass:
		if o.ReclaimPolicy == nil {
			o.ReclaimPolicy = ptr.To(corev1.PersistentVolumeReclaimDelete)
		}
		if o.VolumeBindingMode == nil {
			o.VolumeBindingMode = ptr.To(storagev1.VolumeBindingImmediate)
		}
	case *networkingv1.NetworkPolicy:
		if len(o.Spec.PolicyTypes) == 0 {
			o.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
			if len(o.Spec.Egress) > 0 {
				o.Spec.PolicyTypes = append(o.Spec.PolicyTypes, networkingv1.PolicyTypeEgress)
			}
		}
		def := func(ports []networkingv1.NetworkPolicyPort) {
			for i := range ports {
				if ports[i].Protocol == nil {
					ports[i].Protocol = ptr.To(corev1.ProtocolTCP)
				}
			}
		}
		for _, r := range o.Spec.Ingress {
			def(r.Ports)
		}
		for _, r := range o.Spec.Egress {
			def(r.Ports)
		}
	case *autoscalingv2.HorizontalPodAutoscaler:
		if o.Spec.MinReplicas == nil {
			o.Spec.MinReplicas = ptr.To[int32](1)
		}
		if len(o.Spec.Metrics) == 0 {
			o.Spec.Metrics = []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceCPU,
				Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptr.To[int32](80)}}}}
		}
	case *corev1.LimitRange:
		defaultLimitRange(o)
	case *schedulingv1.PriorityClass:
		if o.PreemptionPolicy == nil {
			o.PreemptionPolicy = ptr.To(corev1.PreemptLowerPriority)
		}
	case *rbacv1.RoleBinding:
		defaultSubjects(o.Subjects, &o.RoleRef)
	case *rbacv1.ClusterRoleBinding:
		defaultSubjects(o.Subjects, &o.RoleRef)
	case *apiextensionsv1.CustomResourceDefinition:
		defaultCRD(o)
	case *unstructured.Unstructured:
		if s := SchemaOf(r); s != nil {
			schemaDefaults(o.Object, s)
		}
	}
}

func defaultSubjects(list []rbacv1.Subject, ref *rbacv1.RoleRef) {
	for i := range list {
		if list[i].APIGroup == "" && list[i].Kind != rbacv1.ServiceAccountKind {
			list[i].APIGroup = rbacv1.GroupName
		}
	}
	if ref.APIGroup == "" {
		ref.APIGroup = rbacv1.GroupName
	}
}

func defaultClaim(o *corev1.PersistentVolumeClaim) {
	if o.Spec.VolumeMode == nil {
		o.Spec.VolumeMode = ptr.To(corev1.PersistentVolumeFilesystem)
	}
}

// validateKind returns validation errors of kinds beyond the core set, worded
// like the API server.
func (c *Cluster) validateKind(r *registry.Resource, obj, old runtime.Object) field.ErrorList {
	var errs field.ErrorList
	spec := field.NewPath("spec")
	add := func(e *field.Error) { errs = append(errs, e) }
	immutable := func(p *field.Path, a, b any) {
		if !reflect.DeepEqual(a, b) {
			add(field.Invalid(p, a, "field is immutable"))
		}
	}
	nonNegative := func(p *field.Path, v *int32) {
		if v != nil && *v < 0 {
			add(field.Invalid(p, *v, "must be greater than or equal to 0"))
		}
	}
	template := func(p *field.Path, t *corev1.PodTemplateSpec, policies ...corev1.RestartPolicy) {
		errs = append(errs, validatePodSpec(&t.Spec, p.Child("spec"))...)
		if !slices.Contains(policies, t.Spec.RestartPolicy) {
			var names []string
			for _, x := range policies {
				names = append(names, string(x))
			}
			add(field.NotSupported(p.Child("spec", "restartPolicy"), t.Spec.RestartPolicy, names))
		}
	}
	switch o := obj.(type) {
	case *appsv1.StatefulSet:
		errs = append(errs, validateSelectorTemplate(o.Spec.Selector, o.Spec.Template.Labels)...)
		nonNegative(spec.Child("replicas"), o.Spec.Replicas)
		// Claim templates count as volumes of the pod template.
		t := o.Spec.Template.DeepCopy()
		for _, v := range o.Spec.VolumeClaimTemplates {
			t.Spec.Volumes = append(t.Spec.Volumes, corev1.Volume{Name: v.Name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
		}
		template(spec.Child("template"), t, corev1.RestartPolicyAlways)
		if was, ok := old.(*appsv1.StatefulSet); ok {
			a, b := was.Spec.DeepCopy(), o.Spec.DeepCopy()
			a.Replicas, a.Template, a.UpdateStrategy, a.RevisionHistoryLimit, a.PersistentVolumeClaimRetentionPolicy, a.MinReadySeconds, a.Ordinals = b.Replicas, b.Template, b.UpdateStrategy, b.RevisionHistoryLimit, b.PersistentVolumeClaimRetentionPolicy, b.MinReadySeconds, b.Ordinals
			if !reflect.DeepEqual(a, b) {
				add(field.Forbidden(spec, "updates to statefulset spec for fields other than 'replicas', 'ordinals', 'template', 'updateStrategy', 'revisionHistoryLimit', 'persistentVolumeClaimRetentionPolicy' and 'minReadySeconds' are forbidden"))
			}
		}
	case *appsv1.DaemonSet:
		errs = append(errs, validateSelectorTemplate(o.Spec.Selector, o.Spec.Template.Labels)...)
		template(spec.Child("template"), &o.Spec.Template, corev1.RestartPolicyAlways)
		if was, ok := old.(*appsv1.DaemonSet); ok {
			immutable(spec.Child("selector"), o.Spec.Selector, was.Spec.Selector)
		}
	case *batchv1.Job:
		errs = append(errs, validateJobSpec(&o.Spec, spec)...)
		template(spec.Child("template"), &o.Spec.Template, corev1.RestartPolicyOnFailure, corev1.RestartPolicyNever)
		if was, ok := old.(*batchv1.Job); ok {
			if ptr.Deref(o.Spec.CompletionMode, "") != batchv1.IndexedCompletion {
				immutable(spec.Child("completions"), o.Spec.Completions, was.Spec.Completions)
			}
			immutable(spec.Child("selector"), o.Spec.Selector, was.Spec.Selector)
			if !ptr.Deref(was.Spec.Suspend, false) {
				immutable(spec.Child("template"), o.Spec.Template, was.Spec.Template)
			}
		}
	case *batchv1.CronJob:
		if len(o.Name) > 52 {
			add(field.Invalid(field.NewPath("metadata", "name"), o.Name, "must be no more than 52 characters"))
		}
		if o.Spec.Schedule == "" {
			add(field.Required(spec.Child("schedule"), ""))
		} else if strings.Contains(o.Spec.Schedule, "TZ") {
			add(field.Invalid(spec.Child("schedule"), o.Spec.Schedule, "cannot use TZ or CRON_TZ in schedule, use timeZone field instead"))
		} else if _, err := parseCron(o.Spec.Schedule); err != nil {
			add(field.Invalid(spec.Child("schedule"), o.Spec.Schedule, err.Error()))
		}
		if p := o.Spec.ConcurrencyPolicy; p != batchv1.AllowConcurrent && p != batchv1.ForbidConcurrent && p != batchv1.ReplaceConcurrent {
			add(field.NotSupported(spec.Child("concurrencyPolicy"), p, []string{"Allow", "Forbid", "Replace"}))
		}
		nonNegative(spec.Child("successfulJobsHistoryLimit"), o.Spec.SuccessfulJobsHistoryLimit)
		nonNegative(spec.Child("failedJobsHistoryLimit"), o.Spec.FailedJobsHistoryLimit)
		errs = append(errs, validateJobSpec(&o.Spec.JobTemplate.Spec, spec.Child("jobTemplate", "spec"))...)
		template(spec.Child("jobTemplate", "spec", "template"), &o.Spec.JobTemplate.Spec.Template, corev1.RestartPolicyOnFailure, corev1.RestartPolicyNever)
	case *corev1.PersistentVolumeClaim:
		errs = append(errs, validateAccessModes(o.Spec.AccessModes, spec.Child("accessModes"))...)
		q, ok := o.Spec.Resources.Requests[corev1.ResourceStorage]
		if !ok {
			add(field.Required(spec.Child("resources").Key("storage"), ""))
		} else if q.Sign() <= 0 {
			add(field.Invalid(spec.Child("resources").Key("storage"), q.String(), "must be greater than zero"))
		}
		if was, ok := old.(*corev1.PersistentVolumeClaim); ok {
			a, b := was.Spec.DeepCopy(), o.Spec.DeepCopy()
			if a.VolumeName == "" {
				a.VolumeName = b.VolumeName
			}
			size, have := b.Resources.Requests[corev1.ResourceStorage], a.Resources.Requests[corev1.ResourceStorage]
			if was.Status.Phase == corev1.ClaimBound {
				a.Resources = b.Resources
			}
			if !equalJSON(a, b) {
				add(field.Forbidden(spec, "spec is immutable after creation except resources.requests and volumeAttributesClassName for bound claims"))
			}
			if cur := was.Status.Capacity[corev1.ResourceStorage]; size.Cmp(have) < 0 && size.Cmp(cur) <= 0 {
				add(field.Forbidden(spec.Child("resources", "requests", "storage"), "field can not be less than status.capacity"))
			}
		}
	case *corev1.PersistentVolume:
		errs = append(errs, validateAccessModes(o.Spec.AccessModes, spec.Child("accessModes"))...)
		if len(o.Spec.Capacity) == 0 {
			add(field.Required(spec.Child("capacity"), ""))
		} else if _, ok := o.Spec.Capacity[corev1.ResourceStorage]; !ok || len(o.Spec.Capacity) > 1 {
			add(field.NotSupported(spec.Child("capacity"), o.Spec.Capacity, []string{"storage"}))
		}
		src := reflect.ValueOf(o.Spec.PersistentVolumeSource)
		n := 0
		for i := range src.NumField() {
			if !src.Field(i).IsNil() {
				n++
			}
		}
		if n == 0 {
			add(field.Required(spec, "must specify a volume type"))
		} else if n > 1 {
			add(field.Forbidden(spec, "may not specify more than 1 volume type"))
		}
		if o.Spec.HostPath != nil && o.Spec.HostPath.Path == "" {
			add(field.Required(spec.Child("hostPath", "path"), ""))
		}
		if o.Spec.Local != nil && (o.Spec.NodeAffinity == nil || o.Spec.NodeAffinity.Required == nil) {
			add(field.Required(spec.Child("nodeAffinity"), "Local volume requires node affinity"))
		}
		if p := o.Spec.PersistentVolumeReclaimPolicy; p != corev1.PersistentVolumeReclaimRetain && p != corev1.PersistentVolumeReclaimDelete && p != corev1.PersistentVolumeReclaimRecycle {
			add(field.NotSupported(spec.Child("persistentVolumeReclaimPolicy"), p, []string{"Delete", "Recycle", "Retain"}))
		}
		if was, ok := old.(*corev1.PersistentVolume); ok && !equalJSON(was.Spec.PersistentVolumeSource, o.Spec.PersistentVolumeSource) {
			add(field.Forbidden(spec.Child("persistentvolumesource"), "spec.persistentvolumesource is immutable after creation"))
		}
	case *storagev1.StorageClass:
		if o.Provisioner == "" {
			add(field.Required(field.NewPath("provisioner"), ""))
		}
		if p := *o.ReclaimPolicy; p != corev1.PersistentVolumeReclaimRetain && p != corev1.PersistentVolumeReclaimDelete {
			add(field.NotSupported(field.NewPath("reclaimPolicy"), p, []string{"Delete", "Retain"}))
		}
		if m := *o.VolumeBindingMode; m != storagev1.VolumeBindingImmediate && m != storagev1.VolumeBindingWaitForFirstConsumer {
			add(field.NotSupported(field.NewPath("volumeBindingMode"), m, []string{"Immediate", "WaitForFirstConsumer"}))
		}
		if was, ok := old.(*storagev1.StorageClass); ok {
			if !reflect.DeepEqual(was.Parameters, o.Parameters) {
				add(field.Forbidden(field.NewPath("parameters"), "updates to parameters are forbidden."))
			}
			if was.Provisioner != o.Provisioner {
				add(field.Forbidden(field.NewPath("provisioner"), "updates to provisioner are forbidden."))
			}
			if *was.ReclaimPolicy != *o.ReclaimPolicy {
				add(field.Forbidden(field.NewPath("reclaimPolicy"), "updates to reclaimPolicy are forbidden."))
			}
			immutable(field.NewPath("volumeBindingMode"), o.VolumeBindingMode, was.VolumeBindingMode)
		}
	case *networkingv1.NetworkPolicy:
		errs = append(errs, validateNetworkPolicy(&o.Spec, spec)...)
	case *autoscalingv2.HorizontalPodAutoscaler:
		if ptr.Deref(o.Spec.MinReplicas, 1) < 1 {
			add(field.Invalid(spec.Child("minReplicas"), *o.Spec.MinReplicas, "must be greater than or equal to 1"))
		}
		if o.Spec.MaxReplicas < 1 {
			add(field.Invalid(spec.Child("maxReplicas"), o.Spec.MaxReplicas, "must be greater than 0"))
		}
		if o.Spec.MaxReplicas < ptr.Deref(o.Spec.MinReplicas, 1) {
			add(field.Invalid(spec.Child("maxReplicas"), o.Spec.MaxReplicas, "must be greater than or equal to `minReplicas`"))
		}
		if o.Spec.ScaleTargetRef.Name == "" {
			add(field.Required(spec.Child("scaleTargetRef", "name"), ""))
		}
		if o.Spec.ScaleTargetRef.Kind == "" {
			add(field.Required(spec.Child("scaleTargetRef", "kind"), ""))
		}
	case *policyv1.PodDisruptionBudget:
		if o.Spec.MinAvailable != nil && o.Spec.MaxUnavailable != nil {
			add(field.Invalid(spec, o.Spec, "minAvailable and maxUnavailable cannot be both set"))
		}
	case *corev1.ResourceQuota:
		for _, k := range sortedNames(o.Spec.Hard) {
			if q := o.Spec.Hard[k]; q.Sign() < 0 {
				add(field.Invalid(spec.Child("hard").Key(string(k)), q.String(), "must be greater than or equal to 0"))
			}
			if !strings.ContainsAny(string(k), "/.") && !slices.Contains(quotaNames, string(k)) {
				add(field.Invalid(spec.Child("hard").Key(string(k)), string(k), "must be a standard resource for quota"))
			}
		}
		if was, ok := old.(*corev1.ResourceQuota); ok && !reflect.DeepEqual(was.Spec.Scopes, o.Spec.Scopes) {
			add(field.Invalid(spec.Child("scopes"), o.Spec.Scopes, "field is immutable"))
		}
	case *corev1.LimitRange:
		errs = append(errs, validateLimitRange(o)...)
	case *schedulingv1.PriorityClass:
		if !strings.HasPrefix(o.Name, "system-") && o.Value > highestUserPriority {
			add(field.Forbidden(field.NewPath("value"), fmt.Sprintf("maximum allowed value of a user defined priority is %v", highestUserPriority)))
		}
		if was, ok := old.(*schedulingv1.PriorityClass); ok {
			if was.Value != o.Value {
				add(field.Forbidden(field.NewPath("value"), "may not be changed in an update."))
			}
			immutable(field.NewPath("preemptionPolicy"), o.PreemptionPolicy, was.PreemptionPolicy)
		} else if strings.HasPrefix(o.Name, "system-") && o.Value < highestUserPriority {
			add(field.Forbidden(field.NewPath("metadata", "name"), "priority class names with 'system-' prefix are reserved for system use only"))
		}
		if o.GlobalDefault {
			for _, x := range listTyped[*schedulingv1.PriorityClass](c, gvrPriorityClasses, "") {
				if x.GlobalDefault && x.Name != o.Name {
					add(field.Forbidden(field.NewPath("globalDefault"), fmt.Sprintf("PriorityClass %v is already marked as default. Only one default can exist", x.Name)))
				}
			}
		}
	case *rbacv1.Role:
		errs = append(errs, validateRules(o.Rules, true)...)
	case *rbacv1.ClusterRole:
		errs = append(errs, validateRules(o.Rules, false)...)
	case *rbacv1.RoleBinding:
		errs = append(errs, validateBinding(o.RoleRef, o.Subjects, true)...)
		if was, ok := old.(*rbacv1.RoleBinding); ok && was.RoleRef != o.RoleRef {
			add(field.Invalid(field.NewPath("roleRef"), o.RoleRef, "cannot change roleRef"))
		}
	case *rbacv1.ClusterRoleBinding:
		errs = append(errs, validateBinding(o.RoleRef, o.Subjects, false)...)
		if was, ok := old.(*rbacv1.ClusterRoleBinding); ok && was.RoleRef != o.RoleRef {
			add(field.Invalid(field.NewPath("roleRef"), o.RoleRef, "cannot change roleRef"))
		}
	case *certificatesv1.CertificateSigningRequest:
		if old == nil {
			if len(o.Spec.Usages) == 0 {
				add(field.Required(spec.Child("usages"), ""))
			}
			if _, err := parseCSR(o.Spec.Request); err != nil {
				add(field.Invalid(spec.Child("request"), o.Spec.Request, fmt.Sprintf("unable to parse csr: %v", err)))
			}
			if !strings.Contains(o.Spec.SignerName, "/") {
				add(field.Invalid(spec.Child("signerName"), o.Spec.SignerName, "must be a fully qualified domain and path of the form 'example.com/signer-name'"))
			}
			if s := o.Spec.ExpirationSeconds; s != nil && *s < 600 {
				add(field.Invalid(spec.Child("expirationSeconds"), *s, "may not specify a duration less than 600 seconds (10 minutes)"))
			}
		}
	case *corev1.Node:
		for i, t := range o.Spec.Taints {
			p := spec.Child("taints").Index(i)
			for _, m := range validation.IsQualifiedName(t.Key) {
				add(field.Invalid(p.Child("key"), t.Key, m))
			}
			if t.Effect != corev1.TaintEffectNoSchedule && t.Effect != corev1.TaintEffectPreferNoSchedule && t.Effect != corev1.TaintEffectNoExecute {
				add(field.NotSupported(p.Child("effect"), t.Effect, []string{"NoSchedule", "PreferNoSchedule", "NoExecute"}))
			}
		}
	case *apiextensionsv1.CustomResourceDefinition:
		errs = append(errs, validateCRD(o)...)
		if was, ok := old.(*apiextensionsv1.CustomResourceDefinition); ok {
			immutable(spec.Child("scope"), o.Spec.Scope, was.Spec.Scope)
			immutable(spec.Child("names", "kind"), o.Spec.Names.Kind, was.Spec.Names.Kind)
		}
	case *unstructured.Unstructured:
		errs = append(errs, validateCustomResource(r, o)...)
	}
	return errs
}

func equalJSON(a, b any) bool {
	x, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(&struct{ V any }{a})
	y, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(&struct{ V any }{b})
	return reflect.DeepEqual(x, y)
}

var quotaNames = strings.Fields(`cpu memory ephemeral-storage pods services replicationcontrollers resourcequotas secrets configmaps persistentvolumeclaims storage`)

func validateAccessModes(modes []corev1.PersistentVolumeAccessMode, p *field.Path) field.ErrorList {
	var errs field.ErrorList
	if len(modes) == 0 {
		return append(errs, field.Required(p, "at least 1 access mode is required"))
	}
	for _, m := range modes {
		switch m {
		case corev1.ReadWriteOnce, corev1.ReadOnlyMany, corev1.ReadWriteMany, corev1.ReadWriteOncePod:
		default:
			errs = append(errs, field.NotSupported(p, m, []string{"ReadOnlyMany", "ReadWriteMany", "ReadWriteOnce", "ReadWriteOncePod"}))
		}
	}
	return errs
}

func validateJobSpec(s *batchv1.JobSpec, p *field.Path) field.ErrorList {
	var errs field.ErrorList
	neg := func(name string, v *int32) {
		if v != nil && *v < 0 {
			errs = append(errs, field.Invalid(p.Child(name), *v, "must be greater than or equal to 0"))
		}
	}
	neg("parallelism", s.Parallelism)
	neg("completions", s.Completions)
	neg("backoffLimit", s.BackoffLimit)
	neg("ttlSecondsAfterFinished", s.TTLSecondsAfterFinished)
	if d := s.ActiveDeadlineSeconds; d != nil && *d < 0 {
		errs = append(errs, field.Invalid(p.Child("activeDeadlineSeconds"), *d, "must be greater than or equal to 0"))
	}
	if m := ptr.Deref(s.CompletionMode, batchv1.NonIndexedCompletion); m == batchv1.IndexedCompletion && s.Completions == nil {
		errs = append(errs, field.Required(p.Child("completions"), "when completion mode is Indexed"))
	}
	return errs
}

func validateNetworkPolicy(s *networkingv1.NetworkPolicySpec, spec *field.Path) field.ErrorList {
	var errs field.ErrorList
	ports := func(list []networkingv1.NetworkPolicyPort, p *field.Path) {
		for i, x := range list {
			pp := p.Child("ports").Index(i)
			if x.Port != nil && x.Port.Type == intstr.Int {
				for _, m := range validation.IsValidPortNum(int(x.Port.IntVal)) {
					errs = append(errs, field.Invalid(pp.Child("port"), x.Port.IntVal, m))
				}
			} else if x.Port != nil {
				for _, m := range validation.IsValidPortName(x.Port.StrVal) {
					errs = append(errs, field.Invalid(pp.Child("port"), x.Port.StrVal, m))
				}
			}
			if x.EndPort != nil && (x.Port == nil || x.Port.Type != intstr.Int) {
				errs = append(errs, field.Invalid(pp.Child("endPort"), *x.EndPort, "may not be specified when `port` is non-numeric"))
			}
		}
	}
	peers := func(list []networkingv1.NetworkPolicyPeer, p *field.Path) {
		for i, x := range list {
			pp := p.Index(i)
			if x.IPBlock != nil {
				if x.PodSelector != nil || x.NamespaceSelector != nil {
					errs = append(errs, field.Forbidden(pp, "may not specify both ipBlock and another peer"))
				}
				if _, _, err := net.ParseCIDR(x.IPBlock.CIDR); err != nil {
					errs = append(errs, field.Invalid(pp.Child("ipBlock", "cidr"), x.IPBlock.CIDR, "must be a valid CIDR value, (e.g. 10.9.8.0/24 or 2001:db8::/64)"))
				}
			} else if x.PodSelector == nil && x.NamespaceSelector == nil {
				errs = append(errs, field.Required(pp, "must specify a peer"))
			}
		}
	}
	for i, r := range s.Ingress {
		p := spec.Child("ingress").Index(i)
		ports(r.Ports, p)
		peers(r.From, p.Child("from"))
	}
	for i, r := range s.Egress {
		p := spec.Child("egress").Index(i)
		ports(r.Ports, p)
		peers(r.To, p.Child("to"))
	}
	for i, t := range s.PolicyTypes {
		if t != networkingv1.PolicyTypeIngress && t != networkingv1.PolicyTypeEgress {
			errs = append(errs, field.NotSupported(spec.Child("policyTypes").Index(i), t, []string{"Ingress", "Egress"}))
		}
	}
	return errs
}

func validateLimitRange(lr *corev1.LimitRange) field.ErrorList {
	var errs field.ErrorList
	for i := range lr.Spec.Limits {
		l := &lr.Spec.Limits[i]
		p := field.NewPath("spec", "limits").Index(i)
		if l.Type == corev1.LimitTypePod {
			if len(l.Default) > 0 {
				errs = append(errs, field.Forbidden(p.Child("default"), "may not be specified when `type` is 'Pod'"))
			}
			if len(l.DefaultRequest) > 0 {
				errs = append(errs, field.Forbidden(p.Child("defaultRequest"), "may not be specified when `type` is 'Pod'"))
			}
		}
		cmp := func(child string, k corev1.ResourceName, a, b corev1.ResourceList, text string) {
			x, okA := a[k]
			y, okB := b[k]
			if okA && okB && x.Cmp(y) > 0 {
				shown := x
				if child == "default" {
					shown = y
				}
				errs = append(errs, field.Invalid(p.Child(child).Key(string(k)), shown.String(), fmt.Sprintf(text, x.String(), y.String())))
			}
		}
		keys := map[corev1.ResourceName]bool{}
		for _, m := range []corev1.ResourceList{l.Min, l.Max, l.Default, l.DefaultRequest} {
			for k := range m {
				keys[k] = true
			}
		}
		for k := range keys {
			cmp("min", k, l.Min, l.Max, "min value %s is greater than max value %s")
			cmp("defaultRequest", k, l.DefaultRequest, l.Max, "default request value %s is greater than max value %s")
			cmp("defaultRequest", k, l.DefaultRequest, l.Default, "default request value %s is greater than default limit value %s")
			cmp("default", k, l.Min, l.Default, "min value %s is greater than default value %s")
			cmp("default", k, l.Default, l.Max, "default value %s is greater than max value %s")
		}
	}
	return errs
}

func validateRules(rules []rbacv1.PolicyRule, isNamespaced bool) field.ErrorList {
	var errs field.ErrorList
	for i, r := range rules {
		p := field.NewPath("rules").Index(i)
		if len(r.Verbs) == 0 {
			errs = append(errs, field.Required(p.Child("verbs"), "verbs must contain at least one value"))
		}
		if len(r.NonResourceURLs) > 0 {
			if isNamespaced {
				errs = append(errs, field.Invalid(p.Child("nonResourceURLs"), r.NonResourceURLs, "namespaced rules cannot apply to non-resource URLs"))
			}
			if len(r.APIGroups)+len(r.Resources)+len(r.ResourceNames) > 0 {
				errs = append(errs, field.Invalid(p.Child("nonResourceURLs"), r.NonResourceURLs, "rules cannot apply to both regular resources and non-resource URLs"))
			}
			continue
		}
		if len(r.APIGroups) == 0 {
			errs = append(errs, field.Required(p.Child("apiGroups"), "resource rules must supply at least one api group"))
		}
		if len(r.Resources) == 0 {
			errs = append(errs, field.Required(p.Child("resources"), "resource rules must supply at least one resource"))
		}
	}
	return errs
}

func validateBinding(ref rbacv1.RoleRef, subjects []rbacv1.Subject, isNamespaced bool) field.ErrorList {
	var errs field.ErrorList
	kinds := []string{"ClusterRole"}
	if isNamespaced {
		kinds = []string{"Role", "ClusterRole"}
	}
	if ref.APIGroup != rbacv1.GroupName {
		errs = append(errs, field.NotSupported(field.NewPath("roleRef", "apiGroup"), ref.APIGroup, []string{rbacv1.GroupName}))
	}
	if !slices.Contains(kinds, ref.Kind) {
		errs = append(errs, field.NotSupported(field.NewPath("roleRef", "kind"), ref.Kind, kinds))
	}
	if ref.Name == "" {
		errs = append(errs, field.Required(field.NewPath("roleRef", "name"), ""))
	}
	for i, s := range subjects {
		p := field.NewPath("subjects").Index(i)
		if s.Name == "" {
			errs = append(errs, field.Required(p.Child("name"), ""))
		}
		switch s.Kind {
		case rbacv1.ServiceAccountKind:
			if s.APIGroup != "" {
				errs = append(errs, field.NotSupported(p.Child("apiGroup"), s.APIGroup, []string{""}))
			}
			if !isNamespaced && s.Namespace == "" {
				errs = append(errs, field.Required(p.Child("namespace"), ""))
			}
		case rbacv1.UserKind, rbacv1.GroupKind:
			if s.APIGroup != rbacv1.GroupName {
				errs = append(errs, field.NotSupported(p.Child("apiGroup"), s.APIGroup, []string{rbacv1.GroupName}))
			}
		default:
			errs = append(errs, field.NotSupported(p.Child("kind"), s.Kind, []string{"ServiceAccount", "User", "Group"}))
		}
	}
	return errs
}

func validateProbe(pr *corev1.Probe, p *field.Path, liveness bool) field.ErrorList {
	if pr == nil {
		return nil
	}
	var errs field.ErrorList
	n := 0
	for _, set := range []bool{pr.Exec != nil, pr.HTTPGet != nil, pr.TCPSocket != nil, pr.GRPC != nil} {
		if set {
			n++
		}
	}
	if n == 0 {
		errs = append(errs, field.Required(p, "must specify a handler type"))
	} else if n > 1 {
		errs = append(errs, field.Forbidden(p.Child("httpGet"), "may not specify more than 1 handler type"))
	}
	if h := pr.HTTPGet; h != nil {
		errs = append(errs, validatePort(h.Port, p.Child("httpGet", "port"))...)
	}
	if h := pr.TCPSocket; h != nil {
		errs = append(errs, validatePort(h.Port, p.Child("tcpSocket", "port"))...)
	}
	if h := pr.Exec; h != nil && len(h.Command) == 0 {
		errs = append(errs, field.Required(p.Child("exec", "command"), ""))
	}
	for name, v := range map[string]int32{"initialDelaySeconds": pr.InitialDelaySeconds, "timeoutSeconds": pr.TimeoutSeconds, "periodSeconds": pr.PeriodSeconds, "successThreshold": pr.SuccessThreshold, "failureThreshold": pr.FailureThreshold} {
		if v < 0 {
			errs = append(errs, field.Invalid(p.Child(name), v, "must be greater than or equal to 0"))
		}
	}
	if liveness && pr.SuccessThreshold != 1 {
		errs = append(errs, field.Invalid(p.Child("successThreshold"), pr.SuccessThreshold, "must be 1"))
	}
	return errs
}

func validatePort(v intstr.IntOrString, p *field.Path) field.ErrorList {
	var errs field.ErrorList
	msgs := validation.IsValidPortName(v.StrVal)
	var shown any = v.StrVal
	if v.Type == intstr.Int {
		msgs, shown = validation.IsValidPortNum(int(v.IntVal)), v.IntVal
	}
	for _, m := range msgs {
		errs = append(errs, field.Invalid(p, shown, m))
	}
	return errs
}

// validateVolumes checks volume definitions and returns their names.
func validateVolumes(s *corev1.PodSpec, p *field.Path) (map[string]bool, field.ErrorList) {
	var errs field.ErrorList
	names := map[string]bool{}
	for i, v := range s.Volumes {
		vp := p.Child("volumes").Index(i)
		if v.Name == "" {
			errs = append(errs, field.Required(vp.Child("name"), ""))
		} else {
			for _, m := range validation.IsDNS1123Label(v.Name) {
				errs = append(errs, field.Invalid(vp.Child("name"), v.Name, m))
			}
		}
		if names[v.Name] {
			errs = append(errs, field.Duplicate(vp.Child("name"), v.Name))
		}
		names[v.Name] = true
		n := 0
		src := reflect.ValueOf(v.VolumeSource)
		for j := range src.NumField() {
			if !src.Field(j).IsNil() {
				if n++; n > 1 {
					name := src.Type().Field(j).Name
					errs = append(errs, field.Forbidden(vp.Child(strings.ToLower(name[:1])+name[1:]), "may not specify more than 1 volume type"))
				}
			}
		}
		switch {
		case n == 0:
			errs = append(errs, field.Required(vp, "must specify a volume type"))
		case v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == "":
			errs = append(errs, field.Required(vp.Child("persistentVolumeClaim", "claimName"), ""))
		case v.ConfigMap != nil && v.ConfigMap.Name == "":
			errs = append(errs, field.Required(vp.Child("configMap", "name"), ""))
		case v.Secret != nil && v.Secret.SecretName == "":
			errs = append(errs, field.Required(vp.Child("secret", "secretName"), ""))
		case v.HostPath != nil && v.HostPath.Path == "":
			errs = append(errs, field.Required(vp.Child("hostPath", "path"), ""))
		}
	}
	return names, errs
}

func validateContainerExtras(ct *corev1.Container, volumes map[string]bool, p *field.Path) field.ErrorList {
	var errs field.ErrorList
	seen := map[string]bool{}
	for i, m := range ct.VolumeMounts {
		mp := p.Child("volumeMounts").Index(i)
		if m.Name == "" {
			errs = append(errs, field.Required(mp.Child("name"), ""))
		}
		if !volumes[m.Name] {
			errs = append(errs, field.NotFound(mp.Child("name"), m.Name))
		}
		if m.MountPath == "" {
			errs = append(errs, field.Required(mp.Child("mountPath"), ""))
		}
		if seen[m.MountPath] {
			errs = append(errs, field.Invalid(mp.Child("mountPath"), m.MountPath, "must be unique"))
		}
		seen[m.MountPath] = true
	}
	for i, e := range ct.Env {
		ep := p.Child("env").Index(i)
		if e.Name == "" {
			errs = append(errs, field.Required(ep.Child("name"), ""))
		}
		if e.ValueFrom != nil && e.Value != "" {
			errs = append(errs, field.Invalid(ep.Child("valueFrom"), "", "may not be specified when `value` is not empty"))
		}
		if e.ValueFrom != nil && e.ValueFrom.ConfigMapKeyRef == nil && e.ValueFrom.SecretKeyRef == nil && e.ValueFrom.FieldRef == nil && e.ValueFrom.ResourceFieldRef == nil {
			errs = append(errs, field.Invalid(ep.Child("valueFrom"), "", "must specify one of: `fieldRef`, `resourceFieldRef`, `configMapKeyRef` or `secretKeyRef`"))
		}
	}
	for i, port := range ct.Ports {
		pp := p.Child("ports").Index(i)
		if port.Name != "" {
			for _, m := range validation.IsValidPortName(port.Name) {
				errs = append(errs, field.Invalid(pp.Child("name"), port.Name, m))
			}
		}
		if port.Protocol != corev1.ProtocolTCP && port.Protocol != corev1.ProtocolUDP && port.Protocol != corev1.ProtocolSCTP {
			errs = append(errs, field.NotSupported(pp.Child("protocol"), port.Protocol, []string{"SCTP", "TCP", "UDP"}))
		}
	}
	errs = append(errs, validateProbe(ct.LivenessProbe, p.Child("livenessProbe"), true)...)
	errs = append(errs, validateProbe(ct.ReadinessProbe, p.Child("readinessProbe"), false)...)
	errs = append(errs, validateProbe(ct.StartupProbe, p.Child("startupProbe"), true)...)
	switch ct.ImagePullPolicy {
	case corev1.PullAlways, corev1.PullIfNotPresent, corev1.PullNever:
	default:
		errs = append(errs, field.NotSupported(p.Child("imagePullPolicy"), ct.ImagePullPolicy, []string{"Always", "IfNotPresent", "Never"}))
	}
	return errs
}
