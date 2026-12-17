package sim

import (
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	"github.com/itdrills/kubedrill/internal/registry"
)

const (
	annotationPrefix = "kubedrill.itdrills.github.io/"
	// staticAnnotation marks the mirror pods of static pods.
	staticAnnotation = annotationPrefix + "static"
	etcdImage        = "registry.k8s.io/etcd:3.6.4-0"
)

var (
	gvrLeases            = coordinationv1.SchemeGroupVersion.WithResource("leases")
	gvrComponentStatuses = corev1.SchemeGroupVersion.WithResource("componentstatuses")
)

// ensureDefaults creates what every cluster has after installation. It also
// upgrades states saved by older versions; objects a user deleted later are
// not created again.
func (c *Cluster) ensureDefaults() {
	if c.st.Extra == nil {
		c.st.Extra = map[string]string{}
	}
	if c.st.Auto == nil {
		c.st.Auto = map[string]bool{}
	}
	if c.st.Scheduled == nil {
		c.st.Scheduled = map[string]time.Time{}
	}
	c.ensureRBAC()
	if c.st.Extra["defaults"] != "" {
		return
	}
	c.st.Extra["defaults"] = "installed"
	add := func(r *registry.Resource, o runtime.Object) { _, _ = c.create(r, o, false) }
	add(res("priorityclasses"), &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: "system-cluster-critical"}, Value: 2000000000, Description: "Used for system critical pods that must run in the cluster, but can be moved to another node if necessary."})
	add(res("priorityclasses"), &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: "system-node-critical"}, Value: 2000001000, Description: "Used for system critical pods that must not be moved from their current node."})
	add(res("storageclasses"), &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: DefaultStorageClass, Annotations: map[string]string{defaultSCAnnotation: "true"}},
		Provisioner: "rancher.io/local-path", VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer)})
	for _, n := range []string{"scheduler", "controller-manager", "etcd-0"} {
		_, _ = c.Store.Create(gvrComponentStatuses, &corev1.ComponentStatus{ObjectMeta: metav1.ObjectMeta{Name: n}, Conditions: []corev1.ComponentCondition{{Type: corev1.ComponentHealthy, Status: corev1.ConditionTrue, Message: "ok"}}})
	}
	cp, ip := c.controlPlaneNode()
	add(res("configmaps"), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kubeadm-config", Namespace: "kube-system"}, Data: map[string]string{"ClusterConfiguration": fmt.Sprintf(
		"apiServer: {}\napiVersion: kubeadm.k8s.io/v1beta4\ncertificatesDir: /etc/kubernetes/pki\nclusterName: kubedrill\ncontrolPlaneEndpoint: %s:6443\netcd:\n  local:\n    dataDir: /var/lib/etcd\nimageRepository: registry.k8s.io\nkind: ClusterConfiguration\nkubernetesVersion: %s\nnetworking:\n  dnsDomain: cluster.local\n  podSubnet: 10.244.0.0/16\n  serviceSubnet: 10.96.0.0/16\n", cp, KubernetesVersion)}})
	add(res("configmaps"), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kubelet-config", Namespace: "kube-system"}, Data: map[string]string{"kubelet": "apiVersion: kubelet.config.k8s.io/v1beta1\nauthentication:\n  anonymous:\n    enabled: false\n  webhook:\n    enabled: true\nauthorization:\n  mode: Webhook\ncgroupDriver: systemd\nclusterDNS:\n- 10.96.0.10\nclusterDomain: cluster.local\nkind: KubeletConfiguration\nrotateCertificates: true\nstaticPodPath: /etc/kubernetes/manifests\n"}})
	add(res("configmaps"), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kube-proxy", Namespace: "kube-system", Labels: map[string]string{"app": "kube-proxy"}}, Data: map[string]string{"config.conf": "apiVersion: kubeproxy.config.k8s.io/v1alpha1\nclusterCIDR: 10.244.0.0/16\nkind: KubeProxyConfiguration\nmode: iptables\n",
		"kubeconfig.conf": fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- cluster:\n    certificate-authority: /var/run/secrets/kubernetes.io/serviceaccount/ca.crt\n    server: https://%s:6443\n  name: default\n", ip)}})
	for _, sa := range []string{"coredns", "kube-proxy"} {
		add(res("serviceaccounts"), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: sa, Namespace: "kube-system"}})
	}
	proxy := map[string]string{"k8s-app": "kube-proxy"}
	proxyImage := "registry.k8s.io/kube-proxy:" + KubernetesVersion
	for _, n := range listTyped[*corev1.Node](c, gvrNodes, "") {
		c.st.NodeImages[n.Name] = append(c.st.NodeImages[n.Name], proxyImage)
		holder := n.Name
		now := metav1.NewMicroTime(c.Clock.Now())
		add(res("leases"), &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: n.Name, Namespace: "kube-node-lease", OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: n.Name, UID: n.UID}}},
			Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder, LeaseDurationSeconds: ptr.To[int32](40), RenewTime: &now}})
	}
	for _, n := range []string{"kube-controller-manager", "kube-scheduler"} {
		add(res("leases"), &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: "kube-system"}, Spec: coordinationv1.LeaseSpec{HolderIdentity: ptr.To(cp + "_" + string(c.newUID())), LeaseDurationSeconds: ptr.To[int32](15)}})
	}
	add(res("daemonsets"), &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "kube-proxy", Namespace: "kube-system", Labels: proxy}, Spec: appsv1.DaemonSetSpec{
		Selector: &metav1.LabelSelector{MatchLabels: proxy},
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: proxy}, Spec: corev1.PodSpec{
			HostNetwork: true, PriorityClassName: "system-node-critical", ServiceAccountName: "kube-proxy", NodeSelector: map[string]string{"kubernetes.io/os": "linux"},
			Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{{Name: "kube-proxy", Image: proxyImage, Command: []string{"/usr/local/bin/kube-proxy", "--config=/var/lib/kube-proxy/config.conf", "--hostname-override=$(NODE_NAME)"},
				Env:             []corev1.EnvVar{{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"}}}},
				SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)},
				VolumeMounts:    []corev1.VolumeMount{{Name: "kube-proxy", MountPath: "/var/lib/kube-proxy"}}}},
			Volumes: []corev1.Volume{{Name: "kube-proxy", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "kube-proxy"}}}}},
		}}}})
}

// syncStaticPods keeps the mirror pods of the control plane: the kubelet
// creates them again when they are deleted through the API.
func (c *Cluster) syncStaticPods() {
	for _, n := range listTyped[*corev1.Node](c, gvrNodes, "") {
		if !isControlPlane(n) {
			continue
		}
		ip := nodeIP(n)
		for _, comp := range []struct {
			name, image, cpu string
			args             []string
		}{
			{"etcd", etcdImage, "100m", []string{"--advertise-client-urls=https://" + ip + ":2379", "--cert-file=/etc/kubernetes/pki/etcd/server.crt", "--client-cert-auth=true", "--data-dir=/var/lib/etcd", "--key-file=/etc/kubernetes/pki/etcd/server.key",
				"--listen-client-urls=https://127.0.0.1:2379,https://" + ip + ":2379", "--name=" + n.Name, "--trusted-ca-file=/etc/kubernetes/pki/etcd/ca.crt"}},
			{"kube-apiserver", "registry.k8s.io/kube-apiserver:" + KubernetesVersion, "250m", []string{"--advertise-address=" + ip, "--allow-privileged=true", "--authorization-mode=Node,RBAC", "--client-ca-file=/etc/kubernetes/pki/ca.crt",
				"--enable-admission-plugins=NodeRestriction", "--etcd-servers=https://127.0.0.1:2379", "--secure-port=6443", "--service-cluster-ip-range=10.96.0.0/16"}},
			{"kube-controller-manager", "registry.k8s.io/kube-controller-manager:" + KubernetesVersion, "200m", []string{"--bind-address=127.0.0.1", "--cluster-cidr=10.244.0.0/16", "--kubeconfig=/etc/kubernetes/controller-manager.conf", "--leader-elect=true", "--service-cluster-ip-range=10.96.0.0/16"}},
			{"kube-scheduler", "registry.k8s.io/kube-scheduler:" + KubernetesVersion, "100m", []string{"--bind-address=127.0.0.1", "--kubeconfig=/etc/kubernetes/scheduler.conf", "--leader-elect=true"}},
		} {
			name := comp.name + "-" + n.Name
			if _, err := c.Store.Get(gvrPods, "kube-system", name); err == nil {
				continue
			}
			if !c.nodeHasImage(n.Name, comp.image) {
				// Pre-pulled: static pods start immediately.
				c.st.NodeImages[n.Name] = append(c.st.NodeImages[n.Name], comp.image)
			}
			hash := fmt.Sprintf("%016x%016x", hash64(name), hash64(name, "2"))
			_, _ = c.create(res("pods"), &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-system",
					Labels:          map[string]string{"component": comp.name, "tier": "control-plane"},
					Annotations:     map[string]string{"kubernetes.io/config.source": "file", "kubernetes.io/config.hash": hash, "kubernetes.io/config.mirror": hash, staticAnnotation: "true"},
					OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: n.Name, UID: n.UID, Controller: ptr.To(true)}}},
				Spec: corev1.PodSpec{
					NodeName: n.Name, HostNetwork: true, PriorityClassName: "system-node-critical",
					Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute}},
					Containers: []corev1.Container{{Name: comp.name, Image: comp.image, Command: append([]string{comp.name}, comp.args...),
						Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(comp.cpu)}}}},
				},
			}, false)
		}
	}
}

// expireEvents removes events after one hour, the default --event-ttl.
func (c *Cluster) expireEvents() {
	now := c.Clock.Now()
	if last, ok := c.st.Scheduled["events"]; ok && now.Sub(last) < time.Minute {
		return
	}
	c.st.Scheduled["events"] = now
	gone := map[string]bool{}
	for _, ev := range listTyped[*corev1.Event](c, gvrEvents, "") {
		t := ev.LastTimestamp.Time
		if t.IsZero() {
			t = ev.CreationTimestamp.Time
		}
		if now.Sub(t) > time.Hour {
			_, _ = c.Store.Delete(gvrEvents, ev.Namespace, ev.Name)
			gone[ev.Name] = true
		}
	}
	for k, n := range c.st.EventIndex {
		if gone[n] {
			delete(c.st.EventIndex, k)
		}
	}
}

func autoKey(kind, ns, name, field string) string {
	return kind + "/" + ns + "/" + name + "#" + field
}

// setAuto records that the cluster, not the user, chose the value of a field.
func (c *Cluster) setAuto(kind string, m metav1.Object, field string) {
	if c.st.Auto == nil {
		c.st.Auto = map[string]bool{}
	}
	c.st.Auto[autoKey(kind, m.GetNamespace(), m.GetName(), field)] = true
}

func (c *Cluster) isAuto(kind string, m metav1.Object, field string) bool {
	return c.st.Auto[autoKey(kind, m.GetNamespace(), m.GetName(), field)]
}

// forgetAuto drops the records of a deleted object.
func (c *Cluster) forgetAuto(kind string, m metav1.Object) {
	prefix := autoKey(kind, m.GetNamespace(), m.GetName(), "")
	for k := range c.st.Auto {
		if strings.HasPrefix(k, prefix) {
			delete(c.st.Auto, k)
		}
	}
}
