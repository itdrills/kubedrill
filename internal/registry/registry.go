// Package registry describes the subset of Kubernetes resources the simulator
// serves. It is the single source of truth for discovery, REST mapping and
// object instantiation.
package registry

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/version"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	kjson "sigs.k8s.io/json"
	"sigs.k8s.io/yaml"
)

// Resource describes one served resource type.
type Resource struct {
	GVR          schema.GroupVersionResource
	Kind         string
	ListKind     string
	Singular     string
	Namespaced   bool
	ShortNames   []string
	Categories   []string
	Subresources []string
	// Virtual resources are computed by the API layer and never stored.
	Virtual bool
	// Storage is the resource under which objects of this version are stored;
	// nil means the version is the storage version itself.
	Storage *Resource
	// ToStorage and FromStorage convert between this version and Storage.
	ToStorage, FromStorage func(runtime.Object) runtime.Object
	// CRD is the definition of a custom resource version, nil for built-ins.
	CRD *apiextensionsv1.CustomResourceDefinition

	New      func() runtime.Object
	NewList  func() runtime.Object
	verbList []string
}

// Stored returns the storage version of the resource.
func (r *Resource) Stored() *Resource {
	if r.Storage != nil {
		return r.Storage
	}
	return r
}

// GVK returns the group/version/kind of the resource.
func (r *Resource) GVK() schema.GroupVersionKind {
	return r.GVR.GroupVersion().WithKind(r.Kind)
}

var standardVerbs = []string{"create", "delete", "deletecollection", "get", "list", "patch", "update", "watch"}

// Verbs returns the verbs advertised in discovery.
func (r *Resource) Verbs() []string {
	if r.verbList != nil {
		return r.verbList
	}
	return standardVerbs
}

// def builds a resource entry. T is the object type, L its list type.
func def[T, L any, PT interface {
	*T
	runtime.Object
}, PL interface {
	*L
	runtime.Object
}](gv schema.GroupVersion, plural, kind string, namespaced bool, shortNames []string, sub ...string) *Resource {
	return &Resource{GVR: gv.WithResource(plural), Kind: kind, ListKind: kind + "List", Singular: strings.ToLower(kind), Namespaced: namespaced,
		ShortNames: shortNames, Subresources: sub,
		New: func() runtime.Object { return PT(new(T)) }, NewList: func() runtime.Object { return PL(new(L)) }}
}

func (r *Resource) inAll() *Resource { r.Categories = []string{"all"}; return r }

var (
	coreV1     = corev1.SchemeGroupVersion
	appsV1     = appsv1.SchemeGroupVersion
	rbacV1     = rbacv1.SchemeGroupVersion
	storageV1  = storagev1.SchemeGroupVersion
	netV1      = networkingv1.SchemeGroupVersion
	admissionV = admissionregistrationv1.SchemeGroupVersion
)

const (
	cluster    = false
	namespaced = true
)

var all = append([]*Resource{
	def[corev1.Namespace, corev1.NamespaceList](coreV1, "namespaces", "Namespace", cluster, []string{"ns"}, "status", "finalize"),
	def[corev1.Node, corev1.NodeList](coreV1, "nodes", "Node", cluster, []string{"no"}, "status"),
	def[corev1.Pod, corev1.PodList](coreV1, "pods", "Pod", namespaced, []string{"po"}, "status", "log", "exec", "attach", "portforward", "eviction", "ephemeralcontainers").inAll(),
	def[corev1.ReplicationController, corev1.ReplicationControllerList](coreV1, "replicationcontrollers", "ReplicationController", namespaced, []string{"rc"}, "status", "scale").inAll(),
	def[corev1.Service, corev1.ServiceList](coreV1, "services", "Service", namespaced, []string{"svc"}, "status").inAll(),
	def[corev1.Endpoints, corev1.EndpointsList](coreV1, "endpoints", "Endpoints", namespaced, []string{"ep"}),
	def[corev1.ConfigMap, corev1.ConfigMapList](coreV1, "configmaps", "ConfigMap", namespaced, []string{"cm"}),
	def[corev1.Secret, corev1.SecretList](coreV1, "secrets", "Secret", namespaced, nil),
	def[corev1.ServiceAccount, corev1.ServiceAccountList](coreV1, "serviceaccounts", "ServiceAccount", namespaced, []string{"sa"}, "token"),
	def[corev1.Event, corev1.EventList](coreV1, "events", "Event", namespaced, []string{"ev"}),
	def[corev1.PersistentVolume, corev1.PersistentVolumeList](coreV1, "persistentvolumes", "PersistentVolume", cluster, []string{"pv"}, "status"),
	def[corev1.PersistentVolumeClaim, corev1.PersistentVolumeClaimList](coreV1, "persistentvolumeclaims", "PersistentVolumeClaim", namespaced, []string{"pvc"}, "status"),
	def[corev1.ResourceQuota, corev1.ResourceQuotaList](coreV1, "resourcequotas", "ResourceQuota", namespaced, []string{"quota"}, "status"),
	def[corev1.LimitRange, corev1.LimitRangeList](coreV1, "limitranges", "LimitRange", namespaced, []string{"limits"}),
	def[corev1.ComponentStatus, corev1.ComponentStatusList](coreV1, "componentstatuses", "ComponentStatus", cluster, []string{"cs"}).verbs("get", "list"),
	def[appsv1.Deployment, appsv1.DeploymentList](appsV1, "deployments", "Deployment", namespaced, []string{"deploy"}, "status", "scale").inAll(),
	def[appsv1.ReplicaSet, appsv1.ReplicaSetList](appsV1, "replicasets", "ReplicaSet", namespaced, []string{"rs"}, "status", "scale").inAll(),
	def[appsv1.StatefulSet, appsv1.StatefulSetList](appsV1, "statefulsets", "StatefulSet", namespaced, []string{"sts"}, "status", "scale").inAll(),
	def[appsv1.DaemonSet, appsv1.DaemonSetList](appsV1, "daemonsets", "DaemonSet", namespaced, []string{"ds"}, "status").inAll(),
	def[appsv1.ControllerRevision, appsv1.ControllerRevisionList](appsV1, "controllerrevisions", "ControllerRevision", namespaced, nil),
	def[batchv1.Job, batchv1.JobList](batchv1.SchemeGroupVersion, "jobs", "Job", namespaced, nil, "status").inAll(),
	def[batchv1.CronJob, batchv1.CronJobList](batchv1.SchemeGroupVersion, "cronjobs", "CronJob", namespaced, []string{"cj"}, "status").inAll(),
	def[autoscalingv2.HorizontalPodAutoscaler, autoscalingv2.HorizontalPodAutoscalerList](autoscalingv2.SchemeGroupVersion, "horizontalpodautoscalers", "HorizontalPodAutoscaler", namespaced, []string{"hpa"}, "status").inAll(),
	def[policyv1.PodDisruptionBudget, policyv1.PodDisruptionBudgetList](policyv1.SchemeGroupVersion, "poddisruptionbudgets", "PodDisruptionBudget", namespaced, []string{"pdb"}, "status"),
	def[discoveryv1.EndpointSlice, discoveryv1.EndpointSliceList](discoveryv1.SchemeGroupVersion, "endpointslices", "EndpointSlice", namespaced, nil),
	def[networkingv1.Ingress, networkingv1.IngressList](netV1, "ingresses", "Ingress", namespaced, []string{"ing"}, "status"),
	def[networkingv1.IngressClass, networkingv1.IngressClassList](netV1, "ingressclasses", "IngressClass", cluster, nil),
	def[networkingv1.NetworkPolicy, networkingv1.NetworkPolicyList](netV1, "networkpolicies", "NetworkPolicy", namespaced, []string{"netpol"}),
	def[rbacv1.Role, rbacv1.RoleList](rbacV1, "roles", "Role", namespaced, nil),
	def[rbacv1.RoleBinding, rbacv1.RoleBindingList](rbacV1, "rolebindings", "RoleBinding", namespaced, nil),
	def[rbacv1.ClusterRole, rbacv1.ClusterRoleList](rbacV1, "clusterroles", "ClusterRole", cluster, nil),
	def[rbacv1.ClusterRoleBinding, rbacv1.ClusterRoleBindingList](rbacV1, "clusterrolebindings", "ClusterRoleBinding", cluster, nil),
	def[storagev1.StorageClass, storagev1.StorageClassList](storageV1, "storageclasses", "StorageClass", cluster, []string{"sc"}),
	def[schedulingv1.PriorityClass, schedulingv1.PriorityClassList](schedulingv1.SchemeGroupVersion, "priorityclasses", "PriorityClass", cluster, []string{"pc"}),
	def[nodev1.RuntimeClass, nodev1.RuntimeClassList](nodev1.SchemeGroupVersion, "runtimeclasses", "RuntimeClass", cluster, nil),
	def[coordinationv1.Lease, coordinationv1.LeaseList](coordinationv1.SchemeGroupVersion, "leases", "Lease", namespaced, nil),
	def[certificatesv1.CertificateSigningRequest, certificatesv1.CertificateSigningRequestList](certificatesv1.SchemeGroupVersion, "certificatesigningrequests", "CertificateSigningRequest", cluster, []string{"csr"}, "status", "approval"),
	def[admissionregistrationv1.MutatingWebhookConfiguration, admissionregistrationv1.MutatingWebhookConfigurationList](admissionV, "mutatingwebhookconfigurations", "MutatingWebhookConfiguration", cluster, nil),
	def[admissionregistrationv1.ValidatingWebhookConfiguration, admissionregistrationv1.ValidatingWebhookConfigurationList](admissionV, "validatingwebhookconfigurations", "ValidatingWebhookConfiguration", cluster, nil),
	def[admissionregistrationv1.ValidatingAdmissionPolicy, admissionregistrationv1.ValidatingAdmissionPolicyList](admissionV, "validatingadmissionpolicies", "ValidatingAdmissionPolicy", cluster, nil),
	def[admissionregistrationv1.ValidatingAdmissionPolicyBinding, admissionregistrationv1.ValidatingAdmissionPolicyBindingList](admissionV, "validatingadmissionpolicybindings", "ValidatingAdmissionPolicyBinding", cluster, nil),
	def[apiextensionsv1.CustomResourceDefinition, apiextensionsv1.CustomResourceDefinitionList](apiextensionsv1.SchemeGroupVersion, "customresourcedefinitions", "CustomResourceDefinition", cluster, []string{"crd", "crds"}, "status"),
}, virtual...)

// virtual resources are answered by the API layer and never stored.
var virtual = []*Resource{
	def[authorizationv1.SelfSubjectAccessReview, authorizationv1.SelfSubjectAccessReview](authorizationv1.SchemeGroupVersion, "selfsubjectaccessreviews", "SelfSubjectAccessReview", cluster, nil).asVirtual("create"),
	def[authorizationv1.SelfSubjectRulesReview, authorizationv1.SelfSubjectRulesReview](authorizationv1.SchemeGroupVersion, "selfsubjectrulesreviews", "SelfSubjectRulesReview", cluster, nil).asVirtual("create"),
	def[authorizationv1.SubjectAccessReview, authorizationv1.SubjectAccessReview](authorizationv1.SchemeGroupVersion, "subjectaccessreviews", "SubjectAccessReview", cluster, nil).asVirtual("create"),
	def[authorizationv1.LocalSubjectAccessReview, authorizationv1.LocalSubjectAccessReview](authorizationv1.SchemeGroupVersion, "localsubjectaccessreviews", "LocalSubjectAccessReview", namespaced, nil).asVirtual("create"),
	def[authenticationv1.SelfSubjectReview, authenticationv1.SelfSubjectReview](authenticationv1.SchemeGroupVersion, "selfsubjectreviews", "SelfSubjectReview", cluster, nil).asVirtual("create"),
	def[authenticationv1.TokenReview, authenticationv1.TokenReview](authenticationv1.SchemeGroupVersion, "tokenreviews", "TokenReview", cluster, nil).asVirtual("create"),
	def[metricsv1beta1.NodeMetrics, metricsv1beta1.NodeMetricsList](metricsv1beta1.SchemeGroupVersion, "nodes", "NodeMetrics", cluster, nil).asVirtual("get", "list"),
	def[metricsv1beta1.PodMetrics, metricsv1beta1.PodMetricsList](metricsv1beta1.SchemeGroupVersion, "pods", "PodMetrics", namespaced, nil).asVirtual("get", "list"),
	hpaV1(),
}

func (r *Resource) verbs(v ...string) *Resource { r.verbList = v; return r }

func (r *Resource) asVirtual(v ...string) *Resource { r.Virtual = true; return r.verbs(v...) }

var (
	byGVR  = map[schema.GroupVersionResource]*Resource{}
	byKind = map[schema.GroupKind]*Resource{}
)

func init() {
	for _, r := range all {
		byGVR[r.GVR] = r
		if r.Storage != nil {
			r.Storage, _ = Lookup(r.Storage.GVR)
			continue
		}
		byKind[r.GVK().GroupKind()] = r
	}
}

// All returns every built-in resource, including virtual ones.
func All() []*Resource { return all }

// Lookup finds a resource by group/version/resource.
func Lookup(gvr schema.GroupVersionResource) (*Resource, bool) {
	r, ok := byGVR[gvr]
	return r, ok
}

// LookupKind finds a resource by group and kind.
func LookupKind(gk schema.GroupKind) (*Resource, bool) {
	r, ok := byKind[gk]
	return r, ok
}

// GroupVersions returns all served group versions, sorted, core first.
func GroupVersions(list []*Resource) []schema.GroupVersion {
	seen := map[schema.GroupVersion]bool{}
	var out []schema.GroupVersion
	for _, r := range list {
		gv := r.GVR.GroupVersion()
		if !seen[gv] {
			seen[gv] = true
			out = append(out, gv)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Group == "" {
			return true
		}
		if out[j].Group == "" {
			return false
		}
		if out[i].Group != out[j].Group {
			return out[i].Group < out[j].Group
		}
		return version.CompareKubeAwareVersionStrings(out[i].Version, out[j].Version) > 0
	})
	return out
}

// ForGroupVersion returns resources of one group version.
func ForGroupVersion(list []*Resource, gv schema.GroupVersion) []*Resource {
	var out []*Resource
	for _, r := range list {
		if r.GVR.GroupVersion() == gv {
			out = append(out, r)
		}
	}
	return out
}

// Decode turns a single JSON or YAML manifest into a typed object of a
// served resource. Unknown fields are reported as errors (strict decoding).
func Decode(data []byte) (*Resource, runtime.Object, error) {
	j, err := yaml.YAMLToJSON(data)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid YAML: %w", err)
	}
	var tm metav1.TypeMeta
	if err := json.Unmarshal(j, &tm); err != nil {
		return nil, nil, fmt.Errorf("invalid manifest: %w", err)
	}
	if tm.APIVersion == "" || tm.Kind == "" {
		return nil, nil, fmt.Errorf("manifest needs apiVersion and kind")
	}
	gv, err := schema.ParseGroupVersion(tm.APIVersion)
	if err != nil {
		return nil, nil, err
	}
	r, ok := LookupKind(schema.GroupKind{Group: gv.Group, Kind: tm.Kind})
	if ok && r.GVR.Version != gv.Version {
		r, ok = byGVR[gv.WithResource(r.GVR.Resource)]
	}
	if !ok {
		return nil, nil, fmt.Errorf("%s %s is not supported by the simulator", tm.APIVersion, tm.Kind)
	}
	obj := r.New()
	strictErrs, err := kjson.UnmarshalStrict(j, obj)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", tm.Kind, err)
	}
	if len(strictErrs) > 0 {
		var msgs []string
		for _, e := range strictErrs {
			msgs = append(msgs, e.Error())
		}
		return nil, nil, fmt.Errorf("%s: strict decoding error: %s", tm.Kind, strings.Join(msgs, ", "))
	}
	if r.Storage != nil {
		return r.Storage, r.ToStorage(obj), nil
	}
	return r, obj, nil
}

// SplitYAML splits a multi-document YAML stream, skipping empty documents.
func SplitYAML(data []byte) [][]byte {
	var out [][]byte
	for _, doc := range strings.Split("\n"+string(data), "\n---") {
		doc = strings.TrimSpace(doc)
		lines := strings.Split(doc, "\n")
		empty := true
		for _, l := range lines {
			t := strings.TrimSpace(l)
			if t != "" && !strings.HasPrefix(t, "#") {
				empty = false
				break
			}
		}
		if !empty {
			out = append(out, []byte(doc))
		}
	}
	return out
}
