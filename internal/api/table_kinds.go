package api

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/duration"
	"k8s.io/client-go/util/jsonpath"
	"k8s.io/utils/ptr"

	"github.com/itdrills/kubedrill/internal/registry"
)

// The columns below follow pkg/printers/internalversion/printers.go of the
// API server.

func wide(names ...string) []col {
	var out []col
	for _, n := range names {
		out = append(out, col{name: n, desc: n + " of the object.", priority: 1})
	}
	return out
}

func str(names ...string) []col {
	out := wide(names...)
	for i := range out {
		out[i].priority = 0
	}
	return out
}

func num(names ...string) []col {
	out := str(names...)
	for i := range out {
		out[i].typ = "integer"
	}
	return out
}

func join(parts ...[]col) []col {
	var out []col
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

var (
	nameCols   = []col{nameCol}
	ageCols    = []col{ageCol}
	createdCol = []col{{name: "Created At", desc: "CreationTimestamp is a timestamp representing the server time when this object was created."}}
)

var kindColumns = map[string][]col{
	"StatefulSet":                      join(nameCols, str("Ready"), ageCols, wide("Containers", "Images")),
	"DaemonSet":                        join(nameCols, num("Desired", "Current", "Ready", "Up-to-date", "Available"), str("Node Selector"), ageCols, wide("Containers", "Images", "Selector")),
	"Job":                              join(nameCols, str("Status", "Completions", "Duration"), ageCols, wide("Containers", "Images", "Selector")),
	"CronJob":                          join(nameCols, str("Schedule", "Timezone"), []col{{name: "Suspend", typ: "boolean", desc: "Suspend of the object."}}, num("Active"), str("Last Schedule"), ageCols, wide("Containers", "Images", "Selector")),
	"PersistentVolume":                 join(nameCols, str("Capacity", "Access Modes", "Reclaim Policy", "Status", "Claim", "StorageClass", "VolumeAttributesClass", "Reason"), ageCols, wide("VolumeMode")),
	"PersistentVolumeClaim":            join(nameCols, str("Status", "Volume", "Capacity", "Access Modes", "StorageClass", "VolumeAttributesClass"), ageCols, wide("VolumeMode")),
	"StorageClass":                     join(nameCols, str("Provisioner", "ReclaimPolicy", "VolumeBindingMode", "AllowVolumeExpansion"), ageCols),
	"HorizontalPodAutoscaler":          join(nameCols, str("Reference", "Targets", "MinPods", "MaxPods", "Replicas"), ageCols),
	"PodDisruptionBudget":              join(nameCols, str("Min Available", "Max Unavailable"), num("Allowed Disruptions"), ageCols),
	"ResourceQuota":                    join(nameCols, str("Request", "Limit"), ageCols),
	"LimitRange":                       join(nameCols, createdCol),
	"PriorityClass":                    join(nameCols, num("Value"), []col{{name: "Global-Default", typ: "boolean", desc: "Whether this is the default."}}, ageCols, wide("PreemptionPolicy")),
	"Role":                             join(nameCols, createdCol),
	"ClusterRole":                      join(nameCols, createdCol),
	"RoleBinding":                      join(nameCols, str("Role"), ageCols, wide("Users", "Groups", "ServiceAccounts")),
	"ClusterRoleBinding":               join(nameCols, str("Role"), ageCols, wide("Users", "Groups", "ServiceAccounts")),
	"CertificateSigningRequest":        join(nameCols, ageCols, str("SignerName", "Requestor", "RequestedDuration", "Condition")),
	"NetworkPolicy":                    join(nameCols, str("Pod-Selector"), ageCols),
	"ComponentStatus":                  join(nameCols, str("Status", "Message", "Error")),
	"Lease":                            join(nameCols, str("Holder"), ageCols),
	"RuntimeClass":                     join(nameCols, str("Handler"), ageCols),
	"ControllerRevision":               join(nameCols, str("Controller"), num("Revision"), ageCols),
	"MutatingWebhookConfiguration":     join(nameCols, num("Webhooks"), ageCols),
	"ValidatingWebhookConfiguration":   join(nameCols, num("Webhooks"), ageCols),
	"ValidatingAdmissionPolicy":        join(nameCols, num("Validations"), str("ParamKind"), ageCols),
	"ValidatingAdmissionPolicyBinding": join(nameCols, str("PolicyName", "ParamRef"), ageCols),
	"CustomResourceDefinition":         join(nameCols, createdCol),
}

func unset[T ~string](p *T) string {
	if p == nil {
		return "<unset>"
	}
	return string(*p)
}

func accessModes(modes []corev1.PersistentVolumeAccessMode) string {
	var out []string
	for _, m := range []struct {
		mode  corev1.PersistentVolumeAccessMode
		short string
	}{{corev1.ReadWriteOnce, "RWO"}, {corev1.ReadOnlyMany, "ROX"}, {corev1.ReadWriteMany, "RWX"}, {corev1.ReadWriteOncePod, "RWOP"}} {
		for _, x := range modes {
			if x == m.mode {
				out = append(out, m.short)
				break
			}
		}
	}
	return strings.Join(out, ",")
}

func subjects(list []rbacv1.Subject) (users, groups, sas string) {
	var u, g, s []string
	for _, x := range list {
		switch x.Kind {
		case rbacv1.UserKind:
			u = append(u, x.Name)
		case rbacv1.GroupKind:
			g = append(g, x.Name)
		case rbacv1.ServiceAccountKind:
			s = append(s, x.Namespace+"/"+x.Name)
		}
	}
	return strings.Join(u, ", "), strings.Join(g, ", "), strings.Join(s, ", ")
}

func (s *Server) kindCells(o runtime.Object) []any {
	switch x := o.(type) {
	case *appsv1.StatefulSet:
		c, i := containersImages(x.Spec.Template.Spec)
		return []any{x.Name, fmt.Sprintf("%d/%d", x.Status.ReadyReplicas, ptr.Deref(x.Spec.Replicas, 0)), s.age(x.CreationTimestamp), c, i}
	case *appsv1.DaemonSet:
		c, i := containersImages(x.Spec.Template.Spec)
		st := x.Status
		return []any{x.Name, int64(st.DesiredNumberScheduled), int64(st.CurrentNumberScheduled), int64(st.NumberReady), int64(st.UpdatedNumberScheduled), int64(st.NumberAvailable),
			labels.FormatLabels(x.Spec.Template.Spec.NodeSelector), s.age(x.CreationTimestamp), c, i, selectorString(x.Spec.Selector)}
	case *batchv1.Job:
		c, i := containersImages(x.Spec.Template.Spec)
		status, completions, took := s.jobCells(x)
		return []any{x.Name, status, completions, took, s.age(x.CreationTimestamp), c, i, selectorString(x.Spec.Selector)}
	case *batchv1.CronJob:
		c, i := containersImages(x.Spec.JobTemplate.Spec.Template.Spec)
		last := "<none>"
		if x.Status.LastScheduleTime != nil {
			last = s.age(*x.Status.LastScheduleTime)
		}
		return []any{x.Name, x.Spec.Schedule, ptr.Deref(x.Spec.TimeZone, "<none>"), ptr.Deref(x.Spec.Suspend, false), int64(len(x.Status.Active)), last, s.age(x.CreationTimestamp), c, i, selectorString(x.Spec.JobTemplate.Spec.Selector)}
	case *corev1.PersistentVolume:
		claim, phase := "", string(x.Status.Phase)
		if r := x.Spec.ClaimRef; r != nil {
			claim = r.Namespace + "/" + r.Name
		}
		if x.DeletionTimestamp != nil {
			phase = "Terminating"
		}
		q := x.Spec.Capacity[corev1.ResourceStorage]
		return []any{x.Name, q.String(), accessModes(x.Spec.AccessModes), string(x.Spec.PersistentVolumeReclaimPolicy), phase, claim, x.Spec.StorageClassName,
			unset(x.Spec.VolumeAttributesClassName), x.Status.Reason, s.age(x.CreationTimestamp), unset(x.Spec.VolumeMode)}
	case *corev1.PersistentVolumeClaim:
		phase, capacity, modes := string(x.Status.Phase), "", ""
		if x.DeletionTimestamp != nil {
			phase = "Terminating"
		}
		if x.Spec.VolumeName != "" {
			q := x.Status.Capacity[corev1.ResourceStorage]
			capacity, modes = q.String(), accessModes(x.Status.AccessModes)
		}
		return []any{x.Name, phase, x.Spec.VolumeName, capacity, modes, ptr.Deref(x.Spec.StorageClassName, ""), unset(x.Spec.VolumeAttributesClassName), s.age(x.CreationTimestamp), unset(x.Spec.VolumeMode)}
	case *storagev1.StorageClass:
		name := x.Name
		if x.Annotations["storageclass.kubernetes.io/is-default-class"] == "true" {
			name += " (default)"
		}
		return []any{name, x.Provisioner, string(ptr.Deref(x.ReclaimPolicy, corev1.PersistentVolumeReclaimDelete)), string(ptr.Deref(x.VolumeBindingMode, storagev1.VolumeBindingImmediate)), ptr.Deref(x.AllowVolumeExpansion, false), s.age(x.CreationTimestamp)}
	case *autoscalingv2.HorizontalPodAutoscaler:
		return []any{x.Name, x.Spec.ScaleTargetRef.Kind + "/" + x.Spec.ScaleTargetRef.Name, hpaTargets(x), fmt.Sprint(ptr.Deref(x.Spec.MinReplicas, 1)), int64(x.Spec.MaxReplicas), int64(x.Status.CurrentReplicas), s.age(x.CreationTimestamp)}
	case *policyv1.PodDisruptionBudget:
		lo, hi := "N/A", "N/A"
		if x.Spec.MinAvailable != nil {
			lo = x.Spec.MinAvailable.String()
		}
		if x.Spec.MaxUnavailable != nil {
			hi = x.Spec.MaxUnavailable.String()
		}
		return []any{x.Name, lo, hi, int64(x.Status.DisruptionsAllowed), s.age(x.CreationTimestamp)}
	case *corev1.ResourceQuota:
		var names []string
		for k := range x.Status.Hard {
			names = append(names, string(k))
		}
		sort.Strings(names)
		var req, lim []string
		for _, n := range names {
			used, hard := x.Status.Used[corev1.ResourceName(n)], x.Status.Hard[corev1.ResourceName(n)]
			t := fmt.Sprintf("%s: %s/%s", n, used.String(), hard.String())
			if strings.HasPrefix(n, "limits.") {
				lim = append(lim, t)
			} else {
				req = append(req, t)
			}
		}
		return []any{x.Name, strings.Join(req, ", "), strings.Join(lim, ", "), s.age(x.CreationTimestamp)}
	case *schedulingv1.PriorityClass:
		return []any{x.Name, int64(x.Value), x.GlobalDefault, s.age(x.CreationTimestamp), string(ptr.Deref(x.PreemptionPolicy, corev1.PreemptLowerPriority))}
	case *corev1.LimitRange, *rbacv1.Role, *rbacv1.ClusterRole, *apiextensionsv1.CustomResourceDefinition:
		m := o.(metav1.Object)
		return []any{m.GetName(), m.GetCreationTimestamp().UTC().Format(time.RFC3339)}
	case *rbacv1.RoleBinding:
		u, g, a := subjects(x.Subjects)
		return []any{x.Name, x.RoleRef.Kind + "/" + x.RoleRef.Name, s.age(x.CreationTimestamp), u, g, a}
	case *rbacv1.ClusterRoleBinding:
		u, g, a := subjects(x.Subjects)
		return []any{x.Name, x.RoleRef.Kind + "/" + x.RoleRef.Name, s.age(x.CreationTimestamp), u, g, a}
	case *certificatesv1.CertificateSigningRequest:
		d := "<none>"
		if x.Spec.ExpirationSeconds != nil {
			d = duration.HumanDuration(time.Duration(*x.Spec.ExpirationSeconds) * time.Second)
		}
		return []any{x.Name, s.age(x.CreationTimestamp), orNone(x.Spec.SignerName), x.Spec.Username, d, csrStatus(x)}
	case *networkingv1.NetworkPolicy:
		return []any{x.Name, selectorString(&x.Spec.PodSelector), s.age(x.CreationTimestamp)}
	case *corev1.ComponentStatus:
		for _, c := range x.Conditions {
			if c.Type == corev1.ComponentHealthy {
				st := "Unhealthy"
				if c.Status == corev1.ConditionTrue {
					st = "Healthy"
				}
				return []any{x.Name, st, c.Message, c.Error}
			}
		}
		return []any{x.Name, "Unknown", "", ""}
	case *coordinationv1.Lease:
		return []any{x.Name, ptr.Deref(x.Spec.HolderIdentity, ""), s.age(x.CreationTimestamp)}
	case *nodev1.RuntimeClass:
		return []any{x.Name, x.Handler, s.age(x.CreationTimestamp)}
	case *appsv1.ControllerRevision:
		owner := "<none>"
		if r := metav1.GetControllerOf(x); r != nil {
			gv, _ := schema.ParseGroupVersion(r.APIVersion)
			owner = strings.ToLower(r.Kind) + "." + gv.Group + "/" + r.Name
		}
		return []any{x.Name, owner, x.Revision, s.age(x.CreationTimestamp)}
	case *admissionregistrationv1.MutatingWebhookConfiguration:
		return []any{x.Name, int64(len(x.Webhooks)), s.age(x.CreationTimestamp)}
	case *admissionregistrationv1.ValidatingWebhookConfiguration:
		return []any{x.Name, int64(len(x.Webhooks)), s.age(x.CreationTimestamp)}
	case *admissionregistrationv1.ValidatingAdmissionPolicy:
		kind := "<unset>"
		if k := x.Spec.ParamKind; k != nil {
			kind = k.APIVersion + "/" + k.Kind
		}
		return []any{x.Name, int64(len(x.Spec.Validations)), kind, s.age(x.CreationTimestamp)}
	case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
		ref := "<unset>"
		if p := x.Spec.ParamRef; p != nil && p.Name != "" {
			if ref = "*/" + p.Name; p.Namespace != "" {
				ref = p.Namespace + "/" + p.Name
			}
		}
		return []any{x.Name, x.Spec.PolicyName, ref, s.age(x.CreationTimestamp)}
	}
	return nil
}

func (s *Server) jobCells(x *batchv1.Job) (status, completions, took string) {
	if n := x.Spec.Completions; n != nil {
		completions = fmt.Sprintf("%d/%d", x.Status.Succeeded, *n)
	} else if p := ptr.Deref(x.Spec.Parallelism, 0); p > 1 {
		completions = fmt.Sprintf("%d/1 of %d", x.Status.Succeeded, p)
	} else {
		completions = fmt.Sprintf("%d/1", x.Status.Succeeded)
	}
	if st := x.Status.StartTime; st != nil {
		end := s.Cluster.Now()
		if x.Status.CompletionTime != nil {
			end = x.Status.CompletionTime.Time
		}
		took = duration.HumanDuration(end.Sub(st.Time))
	}
	status = "Running"
	has := map[batchv1.JobConditionType]bool{}
	for _, c := range x.Status.Conditions {
		has[c.Type] = c.Status == corev1.ConditionTrue
	}
	switch {
	case has[batchv1.JobComplete]:
		status = "Complete"
	case has[batchv1.JobFailed]:
		status = "Failed"
	case x.DeletionTimestamp != nil:
		status = "Terminating"
	case has[batchv1.JobSuspended]:
		status = "Suspended"
	case has[batchv1.JobFailureTarget]:
		status = "FailureTarget"
	case has[batchv1.JobSuccessCriteriaMet]:
		status = "SuccessCriteriaMet"
	}
	return status, completions, took
}

func csrStatus(x *certificatesv1.CertificateSigningRequest) string {
	has := map[certificatesv1.RequestConditionType]bool{}
	for _, c := range x.Status.Conditions {
		has[c.Type] = true
	}
	st := "Pending"
	if has[certificatesv1.CertificateDenied] {
		st = "Denied"
	} else if has[certificatesv1.CertificateApproved] {
		st = "Approved"
	}
	if has[certificatesv1.CertificateFailed] {
		st += ",Failed"
	}
	if len(x.Status.Certificate) > 0 {
		st += ",Issued"
	}
	return st
}

func hpaTargets(h *autoscalingv2.HorizontalPodAutoscaler) string {
	var list []string
	current := map[corev1.ResourceName]autoscalingv2.MetricValueStatus{}
	for _, m := range h.Status.CurrentMetrics {
		if m.Resource != nil {
			current[m.Resource.Name] = m.Resource.Current
		}
	}
	quantity := func(q *resource.Quantity) string {
		if q == nil {
			return "<unknown>"
		}
		return q.String()
	}
	percent := func(p *int32, missing string) string {
		if p == nil {
			return missing
		}
		return fmt.Sprintf("%d%%", *p)
	}
	for _, m := range h.Spec.Metrics {
		var name corev1.ResourceName
		var t autoscalingv2.MetricTarget
		switch {
		case m.Resource != nil:
			name, t = m.Resource.Name, m.Resource.Target
		case m.ContainerResource != nil:
			name, t = m.ContainerResource.Name, m.ContainerResource.Target
		case m.Pods != nil:
			list = append(list, "<unknown>/"+quantity(m.Pods.Target.AverageValue))
			continue
		case m.Object != nil:
			list = append(list, "<unknown>/"+quantity(m.Object.Target.Value))
			continue
		case m.External != nil:
			list = append(list, "<unknown>/"+quantity(m.External.Target.Value))
			continue
		default:
			list = append(list, "<unknown type>")
			continue
		}
		if t.AverageValue != nil {
			list = append(list, fmt.Sprintf("%s: %s/%s", name, quantity(current[name].AverageValue), t.AverageValue))
		} else {
			list = append(list, fmt.Sprintf("%s: %s/%s", name, percent(current[name].AverageUtilization, "<unknown>"), percent(t.AverageUtilization, "<auto>")))
		}
	}
	if len(list) == 0 {
		return "<none>"
	}
	if len(list) > 2 {
		return fmt.Sprintf("%s + %d more...", strings.Join(list[:2], ", "), len(list)-2)
	}
	return strings.Join(list, ", ")
}

// ---------------------------------------------------------------------------
// Custom resources: additionalPrinterColumns

func printerColumns(res *registry.Resource) []apiextensionsv1.CustomResourceColumnDefinition {
	if v := res.Version(); v != nil && len(v.AdditionalPrinterColumns) > 0 {
		return v.AdditionalPrinterColumns
	}
	return []apiextensionsv1.CustomResourceColumnDefinition{{Name: "Age", Type: "date", JSONPath: ".metadata.creationTimestamp"}}
}

func customColumns(res *registry.Resource) []metav1.TableColumnDefinition {
	out := columns(nameCol)
	for _, c := range printerColumns(res) {
		out = append(out, metav1.TableColumnDefinition{Name: c.Name, Type: c.Type, Format: c.Format, Description: c.Description, Priority: c.Priority})
	}
	return out
}

func (s *Server) customCells(res *registry.Resource, u *unstructured.Unstructured) []any {
	cells := []any{u.GetName()}
	for _, c := range printerColumns(res) {
		jp := jsonpath.New(c.Name).AllowMissingKeys(true)
		var cell any
		if err := jp.Parse("{" + c.JSONPath + "}"); err == nil {
			res, err := jp.FindResults(u.Object)
			if err == nil && len(res) > 0 && len(res[0]) > 0 {
				v := res[0][0].Interface()
				switch c.Type {
				case "date":
					cell = "<unknown>"
					if t, err := time.Parse(time.RFC3339, fmt.Sprint(v)); err == nil {
						cell = s.age(metav1.NewTime(t))
					}
				case "string":
					var b bytes.Buffer
					if jp.PrintResults(&b, res[0]) == nil {
						cell = b.String()
					}
				default:
					cell = v
				}
			}
		}
		cells = append(cells, cell)
	}
	return cells
}
