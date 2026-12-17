package sim

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

// Container phases of the simulated runtime.
const (
	cNew         = ""
	cPulling     = "Pulling"
	cPullFailed  = "PullFailed"
	cPullBackOff = "PullBackOff"
	cCreating    = "Creating"
	cRunning     = "Running"
	cTerminated  = "Terminated"
	cDone        = "Done"
)

type termInfo struct {
	ExitCode    int32     `json:"exitCode"`
	Reason      string    `json:"reason"`
	StartedAt   time.Time `json:"startedAt"`
	FinishedAt  time.Time `json:"finishedAt"`
	ContainerID string    `json:"containerID"`
	Message     string    `json:"message,omitempty"`
}

type ctrRT struct {
	Name          string    `json:"name"`
	Image         string    `json:"image"`
	Phase         string    `json:"phase"`
	NextAt        time.Time `json:"nextAt"`
	PullBackoff   int       `json:"pullBackoff"`
	PullError     string    `json:"pullError,omitempty"`
	PullMessage   string    `json:"pullMessage,omitempty"`
	ImageDigest   string    `json:"imageDigest,omitempty"`
	ConfigError   string    `json:"configError,omitempty"`
	Restarts      int32     `json:"restarts"`
	CrashBackoff  int       `json:"crashBackoff"`
	StartedAt     time.Time `json:"startedAt"`
	ContainerID   string    `json:"containerID"`
	ImageID       string    `json:"imageID"`
	Plan          RunPlan   `json:"plan"`
	Term          *termInfo `json:"term,omitempty"`
	ShowTermUntil time.Time `json:"showTermUntil"`
	Ready         bool      `json:"ready"`
	ProbeFails    int32     `json:"probeFails"`
	ProbeOK       int32     `json:"probeOK"`
	NextProbe     time.Time `json:"nextProbe"`
	LiveFails     int32     `json:"liveFails"`
	NextLive      time.Time `json:"nextLive"`
	Lines         []logLine `json:"lines,omitempty"`
	PrevLines     []logLine `json:"prevLines,omitempty"`
	// FS is the writable layer, Ops are its future changes.
	FS        *Files    `json:"fs,omitempty"`
	Ops       []fsOp    `json:"ops,omitempty"`
	FollowPos int       `json:"followPos,omitempty"`
	NextCheck time.Time `json:"nextCheck,omitzero"`
	StartOK   bool      `json:"startOK,omitempty"`
	NextStart time.Time `json:"nextStart,omitzero"`
	StartFail int32     `json:"startFail,omitempty"`
}

// logLine is one line of container output.
type logLine struct {
	At   time.Time `json:"t"`
	Text string    `json:"l"`
}

type podRT struct {
	Node       string    `json:"node"`
	IP         string    `json:"ip"`
	StartTime  time.Time `json:"startTime"`
	NextMount  time.Time `json:"nextMount"`
	Containers []*ctrRT  `json:"containers"`
	// Volumes holds emptyDir and similar volumes.
	Volumes map[string]*Files `json:"volumes,omitempty"`
	Token   string            `json:"token,omitempty"`
	// Kill names a container whose main process was killed from inside.
	Kill string `json:"kill,omitempty"`
	// Initialized is set once all init containers are done.
	Initialized bool `json:"initialized,omitempty"`
	Deadline    bool `json:"deadline,omitempty"`
}

func (p *podRT) ctr(name string) *ctrRT {
	for _, c := range p.Containers {
		if c.Name == name {
			return c
		}
	}
	c := &ctrRT{Name: name}
	p.Containers = append(p.Containers, c)
	return c
}

// podCIDR returns the prefix of pod addresses on a node, e.g. "10.244.1.".
func (c *Cluster) podCIDR(node string) string {
	if o, err := c.Store.Get(gvrNodes, "", node); err == nil {
		if cidr := o.(*corev1.Node).Spec.PodCIDR; strings.HasSuffix(cidr, ".0/24") {
			return strings.TrimSuffix(cidr, "0/24")
		}
	}
	return fmt.Sprintf("10.244.%d.", hash64(node)%200+10)
}

// hostIP returns the address of a node.
func (c *Cluster) hostIP(node string) string {
	if o, err := c.Store.Get(gvrNodes, "", node); err == nil {
		return nodeIP(o.(*corev1.Node))
	}
	return ""
}

// controlPlaneNode returns name and address of the first control-plane node.
func (c *Cluster) controlPlaneNode() (name, ip string) {
	for _, n := range listTyped[*corev1.Node](c, gvrNodes, "") {
		if isControlPlane(n) {
			return n.Name, nodeIP(n)
		}
	}
	return c.opts.Nodes[0].Name, c.opts.Nodes[0].IP
}

func (c *Cluster) hex(n int) string {
	var b strings.Builder
	for b.Len() < n {
		fmt.Fprintf(&b, "%016x", hash64(c.seed, "hex", fmt.Sprint(c.next())))
	}
	return b.String()[:n]
}

// syncKubelet simulates the kubelet of every node for every bound pod.
func (c *Cluster) syncKubelet() {
	now := c.Clock.Now()
	pods := listTyped[*corev1.Pod](c, gvrPods, "")
	alive := map[string]bool{}
	for _, pod := range pods {
		alive[string(pod.UID)] = true
		if pod.Spec.NodeName == "" {
			continue
		}
		rt := c.st.Pods[string(pod.UID)]
		if rt == nil {
			rt = &podRT{Node: pod.Spec.NodeName, StartTime: now}
			c.st.Pods[string(pod.UID)] = rt
		}
		c.syncPod(pod, rt, now)
	}
	for uid := range c.st.Pods {
		if !alive[uid] {
			delete(c.st.Pods, uid)
		}
	}
}

func (c *Cluster) podDeleted(pod *corev1.Pod) {
	if rt := c.st.Pods[string(pod.UID)]; rt != nil {
		for _, ct := range rt.Containers {
			if ct.Phase == cRunning {
				c.recordEvent(pod, "Pod", corev1.EventTypeNormal, "Killing", "Stopping container "+ct.Name, "kubelet", pod.Spec.NodeName)
			}
		}
	}
	delete(c.st.Pods, string(pod.UID))
}

func (c *Cluster) podEvent(pod *corev1.Pod, typ, reason, msg string) {
	c.recordEvent(pod, "Pod", typ, reason, msg, "kubelet", pod.Spec.NodeName)
}

// missingVolumeSources returns FailedMount messages for missing config.
func (c *Cluster) missingVolumeSources(pod *corev1.Pod) []string {
	var out []string
	for _, v := range pod.Spec.Volumes {
		if v.ConfigMap != nil && (v.ConfigMap.Optional == nil || !*v.ConfigMap.Optional) {
			if _, err := c.Store.Get(gvrConfigMaps, pod.Namespace, v.ConfigMap.Name); err != nil {
				out = append(out, fmt.Sprintf("MountVolume.SetUp failed for volume %q : configmap %q not found", v.Name, v.ConfigMap.Name))
			}
		}
		if v.Secret != nil && (v.Secret.Optional == nil || !*v.Secret.Optional) {
			if _, err := c.Store.Get(gvrSecrets, pod.Namespace, v.Secret.SecretName); err != nil {
				out = append(out, fmt.Sprintf("MountVolume.SetUp failed for volume %q : secret %q not found", v.Name, v.Secret.SecretName))
			}
		}
		if v.ConfigMap != nil {
			if o, err := c.Store.Get(gvrConfigMaps, pod.Namespace, v.ConfigMap.Name); err == nil && !ptr.Deref(v.ConfigMap.Optional, false) {
				for _, it := range v.ConfigMap.Items {
					if _, ok := configData(o.(*corev1.ConfigMap))[it.Key]; !ok {
						out = append(out, fmt.Sprintf("MountVolume.SetUp failed for volume %q : configmap references non-existent config key: %s", v.Name, it.Key))
					}
				}
			}
		}
		if v.Secret != nil {
			if o, err := c.Store.Get(gvrSecrets, pod.Namespace, v.Secret.SecretName); err == nil && !ptr.Deref(v.Secret.Optional, false) {
				for _, it := range v.Secret.Items {
					if _, ok := o.(*corev1.Secret).Data[it.Key]; !ok {
						out = append(out, fmt.Sprintf("MountVolume.SetUp failed for volume %q : references non-existent secret key: %s", v.Name, it.Key))
					}
				}
			}
		}
		if v.PersistentVolumeClaim != nil {
			switch pvc := c.claim(pod.Namespace, v.PersistentVolumeClaim.ClaimName); {
			case pvc == nil:
				out = append(out, fmt.Sprintf("Unable to attach or mount volumes: unmounted volumes=[%s], unattached volumes=[], failed to process volumes=[%s]: error processing PVC %s/%s: failed to fetch PVC from API server: persistentvolumeclaims %q not found", v.Name, v.Name, pod.Namespace, v.PersistentVolumeClaim.ClaimName, v.PersistentVolumeClaim.ClaimName))
			case pvc.Status.Phase != corev1.ClaimBound:
				out = append(out, fmt.Sprintf("Unable to attach or mount volumes: unmounted volumes=[%s], unattached volumes=[], failed to process volumes=[%s]: error processing PVC %s/%s: PVC is not bound", v.Name, v.Name, pod.Namespace, pvc.Name))
			}
		}
	}
	return out
}

// resolveEnv returns the environment of a container or a config error
// formatted like the kubelet.
func (c *Cluster) resolveEnv(pod *corev1.Pod, ct *corev1.Container) (map[string]string, string) {
	env := c.serviceEnv(pod)
	getCM := func(name string) (*corev1.ConfigMap, bool) {
		o, err := c.Store.Get(gvrConfigMaps, pod.Namespace, name)
		if err != nil {
			return nil, false
		}
		return o.(*corev1.ConfigMap), true
	}
	getSecret := func(name string) (*corev1.Secret, bool) {
		o, err := c.Store.Get(gvrSecrets, pod.Namespace, name)
		if err != nil {
			return nil, false
		}
		return o.(*corev1.Secret), true
	}
	for _, ef := range ct.EnvFrom {
		if ef.ConfigMapRef != nil {
			cm, ok := getCM(ef.ConfigMapRef.Name)
			if !ok {
				if ef.ConfigMapRef.Optional != nil && *ef.ConfigMapRef.Optional {
					continue
				}
				return nil, fmt.Sprintf("configmap %q not found", ef.ConfigMapRef.Name)
			}
			for k, v := range cm.Data {
				env[ef.Prefix+k] = v
			}
		}
		if ef.SecretRef != nil {
			s, ok := getSecret(ef.SecretRef.Name)
			if !ok {
				if ef.SecretRef.Optional != nil && *ef.SecretRef.Optional {
					continue
				}
				return nil, fmt.Sprintf("secret %q not found", ef.SecretRef.Name)
			}
			for k, v := range s.Data {
				env[ef.Prefix+k] = string(v)
			}
		}
	}
	for _, e := range ct.Env {
		switch {
		case e.ValueFrom == nil:
			env[e.Name] = expandRefs(e.Value, env)
		case e.ValueFrom.ConfigMapKeyRef != nil:
			ref := e.ValueFrom.ConfigMapKeyRef
			optional := ref.Optional != nil && *ref.Optional
			cm, ok := getCM(ref.Name)
			if !ok {
				if optional {
					continue
				}
				return nil, fmt.Sprintf("configmap %q not found", ref.Name)
			}
			v, ok := cm.Data[ref.Key]
			if !ok {
				if optional {
					continue
				}
				return nil, fmt.Sprintf("couldn't find key %s in ConfigMap %s/%s", ref.Key, pod.Namespace, ref.Name)
			}
			env[e.Name] = v
		case e.ValueFrom.SecretKeyRef != nil:
			ref := e.ValueFrom.SecretKeyRef
			optional := ref.Optional != nil && *ref.Optional
			s, ok := getSecret(ref.Name)
			if !ok {
				if optional {
					continue
				}
				return nil, fmt.Sprintf("secret %q not found", ref.Name)
			}
			v, ok := s.Data[ref.Key]
			if !ok {
				if optional {
					continue
				}
				return nil, fmt.Sprintf("couldn't find key %s in Secret %s/%s", ref.Key, pod.Namespace, ref.Name)
			}
			env[e.Name] = string(v)
		case e.ValueFrom.FieldRef != nil:
			env[e.Name] = c.fieldRef(pod, c.st.Pods[string(pod.UID)], e.ValueFrom.FieldRef.FieldPath)
		case e.ValueFrom.ResourceFieldRef != nil:
			env[e.Name] = c.resourceRef(pod, ct, e.ValueFrom.ResourceFieldRef)
		}
	}
	return env, ""
}

// serviceEnv returns the variables the kubelet adds for Services.
func (c *Cluster) serviceEnv(pod *corev1.Pod) map[string]string {
	env := map[string]string{}
	add := func(svc *corev1.Service) {
		if svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == corev1.ClusterIPNone || len(svc.Spec.Ports) == 0 {
			return
		}
		n := strings.ToUpper(strings.ReplaceAll(svc.Name, "-", "_"))
		ip, first := svc.Spec.ClusterIP, svc.Spec.Ports[0]
		env[n+"_SERVICE_HOST"], env[n+"_SERVICE_PORT"] = ip, fmt.Sprint(first.Port)
		env[n+"_PORT"] = fmt.Sprintf("%s://%s:%d", strings.ToLower(string(first.Protocol)), ip, first.Port)
		for _, p := range svc.Spec.Ports {
			proto := string(p.Protocol)
			if p.Name != "" {
				env[n+"_SERVICE_PORT_"+strings.ToUpper(strings.ReplaceAll(p.Name, "-", "_"))] = fmt.Sprint(p.Port)
			}
			k := fmt.Sprintf("%s_PORT_%d_%s", n, p.Port, proto)
			env[k], env[k+"_PROTO"], env[k+"_PORT"], env[k+"_ADDR"] = fmt.Sprintf("%s://%s:%d", strings.ToLower(proto), ip, p.Port), strings.ToLower(proto), fmt.Sprint(p.Port), ip
		}
	}
	if ptr.Deref(pod.Spec.EnableServiceLinks, true) {
		for _, svc := range listTyped[*corev1.Service](c, gvrServices, pod.Namespace) {
			add(svc)
		}
	}
	if o, err := c.Store.Get(gvrServices, "default", "kubernetes"); err == nil {
		add(o.(*corev1.Service))
	}
	return env
}

func (c *Cluster) fieldRef(pod *corev1.Pod, rt *podRT, p string) string {
	mapped := func(m map[string]string) string {
		var out []string
		for _, k := range sortedKeys(m) {
			out = append(out, fmt.Sprintf("%s=%q", k, m[k]))
		}
		return strings.Join(out, "\n")
	}
	if key, ok := strings.CutPrefix(p, "metadata.labels['"); ok {
		return pod.Labels[strings.TrimSuffix(key, "']")]
	}
	if key, ok := strings.CutPrefix(p, "metadata.annotations['"); ok {
		return pod.Annotations[strings.TrimSuffix(key, "']")]
	}
	switch p {
	case "metadata.name":
		return pod.Name
	case "metadata.namespace":
		return pod.Namespace
	case "metadata.uid":
		return string(pod.UID)
	case "metadata.labels":
		return mapped(pod.Labels)
	case "metadata.annotations":
		return mapped(pod.Annotations)
	case "spec.nodeName":
		return pod.Spec.NodeName
	case "spec.serviceAccountName":
		return pod.Spec.ServiceAccountName
	case "status.hostIP", "status.hostIPs":
		return c.hostIP(pod.Spec.NodeName)
	case "status.podIP", "status.podIPs":
		if rt != nil {
			return rt.IP
		}
	}
	return ""
}

func (c *Cluster) resourceRef(pod *corev1.Pod, ct *corev1.Container, ref *corev1.ResourceFieldSelector) string {
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == ref.ContainerName {
			ct = &pod.Spec.Containers[i]
		}
	}
	if ct == nil {
		return ""
	}
	kind, name, _ := strings.Cut(ref.Resource, ".")
	list := ct.Resources.Limits
	if kind == "requests" {
		list = ct.Resources.Requests
	}
	q, ok := list[corev1.ResourceName(name)]
	if !ok && kind == "limits" {
		// Without a limit the container may use what the node has.
		if o, err := c.Store.Get(gvrNodes, "", pod.Spec.NodeName); err == nil {
			q = o.(*corev1.Node).Status.Allocatable[corev1.ResourceName(name)]
		}
	}
	div := ref.Divisor
	if div.IsZero() {
		div = resource.MustParse("1")
	}
	return fmt.Sprint(int64(math.Ceil(q.AsApproximateFloat64() / div.AsApproximateFloat64())))
}

func pullDuration(p *ImageProfile) time.Duration {
	d := time.Second + time.Duration(p.SizeMB/60)*time.Second
	if d > 4*time.Second {
		d = 4 * time.Second
	}
	return d
}

func nextBackoff(cur int) int {
	if cur == 0 {
		return 10
	}
	if cur*2 > 300 {
		return 300
	}
	return cur * 2
}

func (c *Cluster) nodeHasImage(node, image string) bool {
	return slices.Contains(c.st.NodeImages[node], image)
}

func (c *Cluster) syncPod(pod *corev1.Pod, rt *podRT, now time.Time) {
	if msgs := c.missingVolumeSources(pod); len(msgs) > 0 {
		if !now.Before(rt.NextMount) {
			for _, m := range msgs {
				c.podEvent(pod, corev1.EventTypeWarning, "FailedMount", m)
			}
			rt.NextMount = now.Add(15 * time.Second)
		}
		c.writePodStatus(pod, rt, now)
		return
	}
	if rt.IP == "" {
		if pod.Spec.HostNetwork {
			rt.IP = c.hostIP(pod.Spec.NodeName)
		}
		if rt.IP == "" {
			c.st.NextPodIP[pod.Spec.NodeName]++
			rt.IP = fmt.Sprintf("%s%d", c.podCIDR(pod.Spec.NodeName), c.st.NextPodIP[pod.Spec.NodeName]+1)
		}
	}
	if d := pod.Spec.ActiveDeadlineSeconds; d != nil && !now.Before(rt.StartTime.Add(time.Duration(*d)*time.Second)) && !podFinished(pod) {
		for _, ct := range rt.Containers {
			if ct.Phase == cRunning || ct.Phase == cTerminated {
				ct.Term = &termInfo{ExitCode: 137, Reason: "Error", StartedAt: ct.StartedAt, FinishedAt: now, ContainerID: ct.ContainerID}
				ct.Phase = cDone
			}
		}
		rt.Deadline = true
		c.podEvent(pod, corev1.EventTypeNormal, "DeadlineExceeded", "Pod was active on the node longer than the specified deadline")
	}
	if !rt.Deadline && c.syncInit(pod, rt, now) {
		for i := range pod.Spec.Containers {
			c.syncContainer(pod, rt, &pod.Spec.Containers[i], now)
		}
	}
	for i := range pod.Spec.EphemeralContainers {
		e := corev1.Container(pod.Spec.EphemeralContainers[i].EphemeralContainerCommon)
		c.syncContainer(pod, rt, &e, now)
	}
	c.writePodStatus(pod, rt, now)
}

func podFinished(p *corev1.Pod) bool {
	return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

func isSidecar(ct *corev1.Container) bool {
	return ptr.Deref(ct.RestartPolicy, "") == corev1.ContainerRestartPolicyAlways
}

// syncInit runs init containers in order; it reports whether the regular
// containers may start.
func (c *Cluster) syncInit(pod *corev1.Pod, rt *podRT, now time.Time) bool {
	for i := range pod.Spec.InitContainers {
		spec := &pod.Spec.InitContainers[i]
		c.syncContainer(pod, rt, spec, now)
		ct := rt.ctr(spec.Name)
		if isSidecar(spec) {
			if ct.Phase != cRunning || !ct.StartOK {
				if !rt.Initialized {
					return false
				}
			}
			continue
		}
		if ct.Phase != cDone || ct.Term == nil || ct.Term.ExitCode != 0 {
			return false
		}
	}
	rt.Initialized = true
	return true
}

// restarts tells whether a container is restarted after it exits.
func restarts(pod *corev1.Pod, name string, exit int32) bool {
	for i := range pod.Spec.InitContainers {
		if ct := &pod.Spec.InitContainers[i]; ct.Name == name {
			return isSidecar(ct) || exit != 0 && pod.Spec.RestartPolicy != corev1.RestartPolicyNever
		}
	}
	for _, e := range pod.Spec.EphemeralContainers {
		if e.Name == name {
			return false
		}
	}
	return pod.Spec.RestartPolicy == corev1.RestartPolicyAlways || pod.Spec.RestartPolicy == corev1.RestartPolicyOnFailure && exit != 0
}

func (c *Cluster) syncContainer(pod *corev1.Pod, rt *podRT, spec *corev1.Container, now time.Time) {
	ct := rt.ctr(spec.Name)
	image := trimImage(spec.Image)
	if ct.Phase != cNew && ct.Image != image {
		// kubectl set image on a bare pod: the kubelet restarts the container.
		if ct.Phase == cRunning {
			c.podEvent(pod, corev1.EventTypeNormal, "Killing", fmt.Sprintf("Container %s definition changed, will be restarted", spec.Name))
		}
		ct.Phase = cNew
		ct.PullBackoff = 0
		ct.Ready = false
	}
	ct.Image = image
	for step := 0; step < 6; step++ {
		before := ct.Phase
		c.stepContainer(pod, rt, ct, spec, now)
		if ct.Phase == before {
			break
		}
	}
}

func (c *Cluster) stepContainer(pod *corev1.Pod, rt *podRT, ct *ctrRT, spec *corev1.Container, now time.Time) {
	node := pod.Spec.NodeName
	switch ct.Phase {
	case cNew:
		needPull := spec.ImagePullPolicy == corev1.PullAlways || !c.nodeHasImage(node, ct.Image)
		if spec.ImagePullPolicy == corev1.PullNever && !c.nodeHasImage(node, ct.Image) {
			ct.Phase = cPullFailed
			ct.PullError = "ErrImageNeverPull"
			c.podEvent(pod, corev1.EventTypeWarning, "ErrImageNeverPull", fmt.Sprintf("Container image %q is not present with pull policy of Never", ct.Image))
			ct.NextAt = now.Add(time.Hour * 24 * 365)
			return
		}
		if needPull {
			c.podEvent(pod, corev1.EventTypeNormal, "Pulling", fmt.Sprintf("Pulling image %q", ct.Image))
			ct.Phase = cPulling
			// Starts the registry lookup (if enabled) while the pull "runs".
			_ = c.decidePull(ct.Image)
			ct.NextAt = now.Add(pullDuration(profileOf(ct.Image)))
			return
		}
		c.podEvent(pod, corev1.EventTypeNormal, "Pulled", fmt.Sprintf("Container image %q already present on machine", ct.Image))
		ct.Phase = cCreating
	case cPulling:
		if now.Before(ct.NextAt) {
			return
		}
		out := c.decidePull(ct.Image)
		if out.pending {
			// The registry has not answered yet; a real pull would still be
			// resolving the reference, too.
			ct.NextAt = now.Add(time.Second)
			return
		}
		if out.note != "" {
			c.podEvent(pod, corev1.EventTypeWarning, "RegistryUnreachable", out.note)
		}
		p, err := out.profile, out.err
		if err != nil {
			ct.Phase = cPullFailed
			ct.PullError = "ErrImagePull"
			ct.PullMessage = err.Error()
			c.podEvent(pod, corev1.EventTypeWarning, "Failed", fmt.Sprintf("Failed to pull image %q: %s", ct.Image, err.Error()))
			c.podEvent(pod, corev1.EventTypeWarning, "Failed", "Error: ErrImagePull")
			ct.NextAt = now.Add(2 * time.Second)
			return
		}
		d := pullDuration(p)
		c.podEvent(pod, corev1.EventTypeNormal, "Pulled", fmt.Sprintf("Successfully pulled image %q in %.3fs (%.3fs including waiting). Image size: %d bytes.", ct.Image, d.Seconds(), d.Seconds(), p.SizeMB*1000*1000))
		if !c.nodeHasImage(node, ct.Image) {
			c.st.NodeImages[node] = append(c.st.NodeImages[node], ct.Image)
		}
		ct.PullBackoff = 0
		ct.PullError = ""
		ct.PullMessage = ""
		ct.ImageDigest = out.digest
		ct.Phase = cCreating
	case cPullFailed:
		if ct.PullError == "ErrImageNeverPull" || now.Before(ct.NextAt) {
			return
		}
		ct.PullBackoff = nextBackoff(ct.PullBackoff)
		ct.Phase = cPullBackOff
		c.podEvent(pod, corev1.EventTypeNormal, "BackOff", fmt.Sprintf("Back-off pulling image %q", ct.Image))
		c.podEvent(pod, corev1.EventTypeWarning, "Failed", "Error: ImagePullBackOff")
		ct.NextAt = now.Add(time.Duration(ct.PullBackoff) * time.Second)
	case cPullBackOff:
		if now.Before(ct.NextAt) {
			return
		}
		c.podEvent(pod, corev1.EventTypeNormal, "Pulling", fmt.Sprintf("Pulling image %q", ct.Image))
		ct.Phase = cPulling
		ct.NextAt = now.Add(time.Second)
	case cCreating:
		env, cfgErr := c.resolveEnv(pod, spec)
		if cfgErr == "" && mustNotBeRoot(pod, spec) {
			if runAsUser(pod, spec) == 0 {
				cfgErr = fmt.Sprintf("container has runAsNonRoot and image will run as root (pod: \"%s_%s(%s)\", container: %s)", pod.Name, pod.Namespace, pod.UID, spec.Name)
			}
		}
		if cfgErr != "" {
			if ct.ConfigError != cfgErr || !now.Before(ct.NextAt) {
				c.podEvent(pod, corev1.EventTypeWarning, "Failed", "Error: "+cfgErr)
				ct.NextAt = now.Add(10 * time.Second)
			}
			ct.ConfigError = cfgErr
			return
		}
		ct.ConfigError = ""
		c.startContainer(pod, rt, ct, spec, env, now)
	case cRunning:
		c.progress(pod, rt, ct, spec, now)
		if rt.Kill == ct.Name {
			rt.Kill = ""
			exit := int32(143)
			if ct.Plan.Server != "" {
				exit = 0
			}
			c.terminate(pod, ct, exit, "", now)
			return
		}
		if !ct.Plan.LongRunning && !now.Before(ct.StartedAt.Add(ct.Plan.RunFor)) {
			c.terminate(pod, ct, ct.Plan.ExitCode, ct.Plan.Reason, now)
			return
		}
		c.probe(pod, rt, ct, spec, now)
	case cTerminated:
		if now.Before(ct.NextAt) {
			return
		}
		ct.Restarts++
		c.podEvent(pod, corev1.EventTypeNormal, "Pulled", fmt.Sprintf("Container image %q already present on machine", ct.Image))
		ct.Phase = cCreating
	case cDone:
	}
}

func mustNotBeRoot(pod *corev1.Pod, spec *corev1.Container) bool {
	if s := spec.SecurityContext; s != nil && s.RunAsNonRoot != nil {
		return *s.RunAsNonRoot
	}
	return pod.Spec.SecurityContext != nil && ptr.Deref(pod.Spec.SecurityContext.RunAsNonRoot, false)
}

// progress applies what the main process has done up to now.
func (c *Cluster) progress(pod *corev1.Pod, rt *podRT, ct *ctrRT, spec *corev1.Container, now time.Time) {
	if len(ct.Ops) > 0 && !ct.Ops[0].At.After(now) {
		v := c.containerView(pod, rt, ct, spec)
		for len(ct.Ops) > 0 && !ct.Ops[0].At.After(now) {
			v.apply(ct.Ops[0])
			ct.Ops = ct.Ops[1:]
		}
	}
	if f := ct.Plan.Follow; f != "" {
		d, _ := c.containerView(pod, rt, ct, spec).read(f)
		if ct.FollowPos > len(d) {
			ct.FollowPos = 0
		}
		if ct.FollowPos == 0 && len(ct.Lines) > 0 {
			// The lines present at start were printed already.
			ct.FollowPos = len(d)
		}
		for _, l := range lines(d[ct.FollowPos:]) {
			if len(ct.Lines) >= maxLogLines {
				ct.Lines = ct.Lines[1:]
			}
			ct.Lines = append(ct.Lines, logLine{At: now, Text: l})
		}
		ct.FollowPos = len(d)
	}
	if ct.Plan.Recheck && !now.Before(ct.NextCheck) {
		// A loop waiting for a Service, a file, ...: look again.
		ct.NextCheck = now.Add(5 * time.Second)
		env, cfgErr := c.resolveEnv(pod, spec)
		if cfgErr != "" {
			return
		}
		plan, out, ops := c.planRun(pod, rt, ct, spec, env, now)
		for len(ct.Lines) > 0 && !ct.Lines[len(ct.Lines)-1].At.Before(now) {
			ct.Lines = ct.Lines[:len(ct.Lines)-1]
		}
		ct.Lines = append(ct.Lines, out...)
		ct.Lines = ct.Lines[max(0, len(ct.Lines)-maxLogLines):]
		if !plan.LongRunning {
			plan.RunFor = now.Sub(ct.StartedAt) + plan.RunFor - time.Second
		}
		ct.Plan, ct.Ops = plan, ops
	}
}

func (c *Cluster) startContainer(pod *corev1.Pod, rt *podRT, ct *ctrRT, spec *corev1.Container, env map[string]string, now time.Time) {
	ct.ContainerID = "containerd://" + c.hex(64)
	ref := ParseImage(ct.Image)
	digest := ct.ImageDigest
	if digest == "" {
		digest = c.knownDigest(ct.Image)
	}
	if digest == "" {
		digest = "sha256:" + fmt.Sprintf("%016x%016x%016x%016x", hash64(ref.Full()), hash64(ref.Full(), "1"), hash64(ref.Full(), "2"), hash64(ref.Full(), "3"))
	}
	ct.ImageID = ref.Repo() + "@" + digest
	c.podEvent(pod, corev1.EventTypeNormal, "Created", "Created container: "+spec.Name)
	ct.Phase = cRunning
	ct.StartedAt = now
	ct.FS, ct.FollowPos, ct.NextCheck = newFiles(), 0, now.Add(5*time.Second)
	ct.Plan, ct.Lines, ct.Ops = c.planRun(pod, rt, ct, spec, env, now)
	if e := ct.Plan.StartError; e != "" {
		c.podEvent(pod, corev1.EventTypeWarning, "Failed", "Error: "+e)
		ct.StartedAt = time.Unix(0, 0).UTC()
		c.terminate(pod, ct, 128, "StartError", now)
		ct.Term.Message = e
		return
	}
	c.podEvent(pod, corev1.EventTypeNormal, "Started", "Started container "+spec.Name)
	c.progress(pod, rt, ct, spec, now)
	if l := spec.Lifecycle; l != nil && l.PostStart != nil && l.PostStart.Exec != nil && !ct.Plan.NeedStdin {
		p := c.newProcess(pod, rt, ct, spec, env, false)
		_ = p.call(l.PostStart.Exec.Command, stdio{in: bufio.NewReader(strings.NewReader("")), out: io.Discard, err: io.Discard})
	}
	ct.StartOK = spec.StartupProbe == nil
	ct.StartFail = 0
	if spec.StartupProbe != nil {
		ct.NextStart = now.Add(time.Duration(spec.StartupProbe.InitialDelaySeconds) * time.Second)
	}
	ct.Ready = spec.ReadinessProbe == nil && ct.StartOK
	ct.ProbeFails, ct.ProbeOK, ct.LiveFails = 0, 0, 0
	if spec.ReadinessProbe != nil {
		ct.NextProbe = now.Add(time.Duration(spec.ReadinessProbe.InitialDelaySeconds) * time.Second)
	}
	if spec.LivenessProbe != nil {
		ct.NextLive = now.Add(time.Duration(spec.LivenessProbe.InitialDelaySeconds) * time.Second)
	}
}

func (c *Cluster) terminate(pod *corev1.Pod, ct *ctrRT, exit int32, reason string, now time.Time) {
	if reason == "" {
		reason = "Completed"
		if exit != 0 {
			reason = "Error"
		}
	}
	ct.Term = &termInfo{ExitCode: exit, Reason: reason, StartedAt: ct.StartedAt, FinishedAt: now, ContainerID: ct.ContainerID}
	for len(ct.Lines) > 0 && ct.Lines[len(ct.Lines)-1].At.After(now) {
		ct.Lines = ct.Lines[:len(ct.Lines)-1]
	}
	ct.PrevLines, ct.Ops = ct.Lines, nil
	ct.Ready = false
	ct.ShowTermUntil = now.Add(2 * time.Second)
	if !restarts(pod, ct.Name, exit) {
		ct.Phase = cDone
		return
	}
	ct.Phase = cTerminated
	if ct.Restarts == 0 {
		// Like the kubelet, the first restart happens almost immediately;
		// the exponential back-off starts with the second crash.
		ct.NextAt = now.Add(2 * time.Second)
	} else {
		ct.CrashBackoff = nextBackoff(ct.CrashBackoff)
		ct.NextAt = now.Add(time.Duration(ct.CrashBackoff) * time.Second)
	}
	c.podEvent(pod, corev1.EventTypeWarning, "BackOff", fmt.Sprintf("Back-off restarting failed container %s in pod %s_%s(%s)", ct.Name, pod.Name, pod.Namespace, pod.UID))
}

// probeResult evaluates a probe against the simulated process.
func (c *Cluster) probeResult(pod *corev1.Pod, pr *corev1.Probe, rt *podRT, ct *ctrRT, spec *corev1.Container) (bool, string) {
	listening := func(port int32) bool { return slices.Contains(ct.Plan.Ports, port) }
	resolvePort := func(p intstr.IntOrString) int32 {
		if p.Type == intstr.Int {
			return p.IntVal
		}
		for _, cp := range spec.Ports {
			if cp.Name == p.StrVal {
				return cp.ContainerPort
			}
		}
		return 0
	}
	switch {
	case pr.HTTPGet != nil:
		port := resolvePort(pr.HTTPGet.Port)
		scheme := strings.ToLower(string(pr.HTTPGet.Scheme))
		url := fmt.Sprintf("%s://%s:%d%s", scheme, rt.IP, port, pr.HTTPGet.Path)
		if port == 0 {
			return false, fmt.Sprintf("Get %q: invalid port name %q", url, pr.HTTPGet.Port.StrVal)
		}
		if !listening(port) {
			return false, fmt.Sprintf("Get %q: dial tcp %s:%d: connect: connection refused", url, rt.IP, port)
		}
		if p := profileOf(ct.Image); len(p.HealthPaths) > 0 && !slices.Contains(p.HealthPaths, pr.HTTPGet.Path) {
			return false, "HTTP probe failed with statuscode: 404"
		}
		if ct.Plan.Server == "nginx" || ct.Plan.Server == "httpd" || ct.Plan.Server == "python" || ct.Plan.Server == "busybox-httpd" {
			if r := c.answer(&target{pod: pod, rt: rt, ct: ct, spec: spec, port: port}, nil, "GET", rt.IP, pr.HTTPGet.Path); r.code >= 400 {
				return false, fmt.Sprintf("HTTP probe failed with statuscode: %d", r.code)
			}
		}
		return true, ""
	case pr.TCPSocket != nil:
		port := resolvePort(pr.TCPSocket.Port)
		if !listening(port) {
			return false, fmt.Sprintf("dial tcp %s:%d: connect: connection refused", rt.IP, port)
		}
		return true, ""
	case pr.Exec != nil:
		env, _ := c.resolveEnv(pod, spec)
		p := c.newProcess(pod, rt, ct, spec, env, false)
		if !p.canExec(pr.Exec.Command[0]) {
			return false, fmt.Sprintf("command timed out or failed to start: OCI runtime exec failed: exec failed: unable to start container process: %s: unknown", execError(p, pr.Exec.Command[0]))
		}
		var out bytes.Buffer
		if code := p.call(pr.Exec.Command, stdio{in: bufio.NewReader(strings.NewReader("")), out: &out, err: &out}); code != 0 {
			return false, strings.TrimSpace(out.String())
		}
		return true, ""
	}
	return true, ""
}

func (c *Cluster) probe(pod *corev1.Pod, rt *podRT, ct *ctrRT, spec *corev1.Container, now time.Time) {
	if pr := spec.StartupProbe; pr != nil && !ct.StartOK {
		if now.Before(ct.NextStart) {
			return
		}
		ct.NextStart = now.Add(time.Duration(pr.PeriodSeconds) * time.Second)
		ok, msg := c.probeResult(pod, pr, rt, ct, spec)
		if !ok {
			ct.StartFail++
			c.podEvent(pod, corev1.EventTypeWarning, "Unhealthy", "Startup probe failed: "+msg)
			if ct.StartFail >= pr.FailureThreshold {
				c.podEvent(pod, corev1.EventTypeNormal, "Killing", fmt.Sprintf("Container %s failed startup probe, will be restarted", ct.Name))
				c.terminate(pod, ct, 137, "Error", now)
			}
			return
		}
		ct.StartOK = true
		ct.Ready = spec.ReadinessProbe == nil
	}
	if pr := spec.ReadinessProbe; pr != nil && !now.Before(ct.NextProbe) {
		ok, msg := c.probeResult(pod, pr, rt, ct, spec)
		ct.NextProbe = now.Add(time.Duration(pr.PeriodSeconds) * time.Second)
		if ok {
			ct.ProbeFails = 0
			ct.ProbeOK++
			if ct.ProbeOK >= pr.SuccessThreshold {
				ct.Ready = true
			}
		} else {
			ct.ProbeOK = 0
			ct.ProbeFails++
			c.podEvent(pod, corev1.EventTypeWarning, "Unhealthy", "Readiness probe failed: "+msg)
			if ct.ProbeFails >= pr.FailureThreshold {
				ct.Ready = false
			}
		}
	}
	if pr := spec.LivenessProbe; pr != nil && !now.Before(ct.NextLive) {
		ok, msg := c.probeResult(pod, pr, rt, ct, spec)
		ct.NextLive = now.Add(time.Duration(pr.PeriodSeconds) * time.Second)
		if ok {
			ct.LiveFails = 0
			return
		}
		ct.LiveFails++
		c.podEvent(pod, corev1.EventTypeWarning, "Unhealthy", "Liveness probe failed: "+msg)
		if ct.LiveFails >= pr.FailureThreshold {
			c.podEvent(pod, corev1.EventTypeNormal, "Killing", fmt.Sprintf("Container %s failed liveness probe, will be restarted", ct.Name))
			c.terminate(pod, ct, 137, "Error", now)
		}
	}
}

// containerStatus renders one container; init containers report Ready when
// they have completed.
func (c *Cluster) containerStatus(pod *corev1.Pod, rt *podRT, ct *ctrRT, spec *corev1.Container, init bool, now time.Time) corev1.ContainerStatus {
	waiting := func(reason string) corev1.ContainerStatus {
		return corev1.ContainerStatus{Name: spec.Name, Image: spec.Image, Started: ptr.To(false), State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}}
	}
	if ct == nil || ct.Phase == cNew {
		if len(pod.Spec.InitContainers) > 0 && !rt.Initialized {
			return waiting("PodInitializing")
		}
		return waiting("ContainerCreating")
	}
	cs := corev1.ContainerStatus{Name: spec.Name, Image: spec.Image, ImageID: ct.ImageID, RestartCount: ct.Restarts, Ready: ct.Ready && ct.Phase == cRunning}
	started := ct.Phase == cRunning && ct.StartOK
	cs.Started = &started
	if ct.Term != nil {
		cs.LastTerminationState = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode: ct.Term.ExitCode, Reason: ct.Term.Reason, StartedAt: metav1.NewTime(ct.Term.StartedAt), Message: ct.Term.Message,
			FinishedAt: metav1.NewTime(ct.Term.FinishedAt), ContainerID: ct.Term.ContainerID}}
	}
	switch ct.Phase {
	case cRunning:
		cs.ContainerID = ct.ContainerID
		cs.State.Running = &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(ct.StartedAt)}
	case cTerminated, cDone:
		cs.ContainerID = ct.ContainerID
		if ct.Phase == cDone || now.Before(ct.ShowTermUntil) {
			t := ct.Term
			cs.State.Terminated = &corev1.ContainerStateTerminated{ExitCode: t.ExitCode, Reason: t.Reason, Message: t.Message,
				StartedAt: metav1.NewTime(t.StartedAt), FinishedAt: metav1.NewTime(t.FinishedAt), ContainerID: t.ContainerID}
			cs.LastTerminationState = corev1.ContainerState{}
		} else {
			cs.State.Waiting = &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff",
				Message: fmt.Sprintf("back-off %ds restarting failed container=%s pod=%s_%s(%s)", max(ct.CrashBackoff, 10), spec.Name, pod.Name, pod.Namespace, pod.UID)}
		}
	default:
		w := &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}
		switch ct.Phase {
		case cPullFailed:
			w.Reason = ct.PullError
			if ct.PullError == "ErrImagePull" {
				w.Message = ct.PullMessage
				if w.Message == "" { // state saved by an older version
					if _, err := ResolveImage(ct.Image); err != nil {
						w.Message = err.Error()
					}
				}
			} else {
				w.Message = fmt.Sprintf("Container image %q is not present with pull policy of Never", ct.Image)
			}
		case cPullBackOff:
			w.Reason = "ImagePullBackOff"
			w.Message = fmt.Sprintf("Back-off pulling image %q", ct.Image)
		case cCreating:
			if ct.ConfigError != "" {
				w.Reason = "CreateContainerConfigError"
				w.Message = ct.ConfigError
			}
		}
		cs.State.Waiting = w
	}
	if init && !isSidecar(spec) {
		cs.Ready = ct.Phase == cDone && ct.Term.ExitCode == 0
	}
	return cs
}

// writePodStatus renders the runtime state into pod.status.
func (c *Cluster) writePodStatus(pod *corev1.Pod, rt *podRT, now time.Time) {
	old := pod.Status.DeepCopy()
	st := corev1.PodStatus{QOSClass: old.QOSClass}
	if st.QOSClass == "" {
		st.QOSClass = qosClass(&pod.Spec)
	}
	start := metav1.NewTime(rt.StartTime)
	st.StartTime = &start
	if ip := c.hostIP(pod.Spec.NodeName); ip != "" {
		st.HostIP = ip
		st.HostIPs = []corev1.HostIP{{IP: ip}}
	}
	if rt.IP != "" {
		st.PodIP = rt.IP
		st.PodIPs = []corev1.PodIP{{IP: rt.IP}}
	}
	allReady, anyRunning, allStarted := true, false, true
	allDone, anyFailed := true, false
	for i := range pod.Spec.Containers {
		spec := &pod.Spec.Containers[i]
		ct := rt.ctr(spec.Name)
		cs := c.containerStatus(pod, rt, ct, spec, false, now)
		switch {
		case ct.Phase == cDone:
			anyFailed = anyFailed || ct.Term.ExitCode != 0
		case ct.Phase == cRunning, ct.Phase == cTerminated:
			anyRunning, allDone = true, false // a pod stays Running while restarting
		default:
			allDone = false
			if ct.Restarts == 0 && ct.Term == nil {
				allStarted = false
			}
		}
		allReady = allReady && cs.Ready
		st.ContainerStatuses = append(st.ContainerStatuses, cs)
	}
	for i := range pod.Spec.InitContainers {
		spec := &pod.Spec.InitContainers[i]
		ct := rt.ctr(spec.Name)
		cs := c.containerStatus(pod, rt, ct, spec, true, now)
		if isSidecar(spec) {
			allReady = allReady && cs.Ready
		} else if ct.Phase == cDone && ct.Term.ExitCode != 0 {
			allDone, anyFailed = true, true
		}
		st.InitContainerStatuses = append(st.InitContainerStatuses, cs)
	}
	for i := range pod.Spec.EphemeralContainers {
		spec := corev1.Container(pod.Spec.EphemeralContainers[i].EphemeralContainerCommon)
		cs := c.containerStatus(pod, rt, rt.ctr(spec.Name), &spec, false, now)
		cs.Ready, cs.Started = false, nil
		st.EphemeralContainerStatuses = append(st.EphemeralContainerStatuses, cs)
	}
	if rt.Deadline {
		allDone, anyFailed = true, true
		st.Reason, st.Message = "DeadlineExceeded", "Pod was active on the node longer than the specified deadline"
	}
	switch {
	case allDone && len(pod.Spec.Containers) > 0:
		if anyFailed {
			st.Phase = corev1.PodFailed
		} else {
			st.Phase = corev1.PodSucceeded
		}
	case anyRunning && allStarted:
		st.Phase = corev1.PodRunning
	default:
		st.Phase = corev1.PodPending
	}
	cond := func(t corev1.PodConditionType, ok bool, reason, msg string) corev1.PodCondition {
		s := corev1.ConditionFalse
		if ok {
			s = corev1.ConditionTrue
			reason, msg = "", ""
		}
		pc := corev1.PodCondition{Type: t, Status: s, Reason: reason, Message: msg, LastTransitionTime: metav1.NewTime(now)}
		for _, oc := range old.Conditions {
			if oc.Type == t && oc.Status == s {
				pc.LastTransitionTime = oc.LastTransitionTime
			}
		}
		return pc
	}
	var notReady []string
	for _, cs := range st.ContainerStatuses {
		if !cs.Ready {
			notReady = append(notReady, cs.Name)
		}
	}
	nr := "containers with unready status: [" + strings.Join(notReady, " ") + "]"
	readyReason := "ContainersNotReady"
	if st.Phase == corev1.PodSucceeded || st.Phase == corev1.PodFailed {
		readyReason = "PodCompleted"
		nr = ""
	}
	st.Conditions = []corev1.PodCondition{
		cond(corev1.PodReadyToStartContainers, rt.IP != "", "", ""),
		cond(corev1.PodInitialized, rt.Initialized || len(pod.Spec.InitContainers) == 0, "ContainersNotInitialized", incompleteInit(st.InitContainerStatuses)),
		cond(corev1.PodReady, allReady && st.Phase == corev1.PodRunning, readyReason, nr),
		cond(corev1.ContainersReady, allReady && st.Phase == corev1.PodRunning, readyReason, nr),
		cond(corev1.PodScheduled, true, "", ""),
	}
	for _, oc := range old.Conditions {
		// Conditions of other controllers, e.g. DisruptionTarget.
		if oc.Type == corev1.DisruptionTarget {
			st.Conditions = append(st.Conditions, oc)
		}
	}
	st.ObservedGeneration = pod.Generation
	pod.Status = st
	_, _ = c.Store.Update(gvrPods, pod)
}

func incompleteInit(list []corev1.ContainerStatus) string {
	var names []string
	for _, cs := range list {
		if !cs.Ready {
			names = append(names, cs.Name)
		}
	}
	return "containers with incomplete status: [" + strings.Join(names, " ") + "]"
}
