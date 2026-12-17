package sim

import (
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	volumehelpers "k8s.io/component-helpers/storage/volume"
	"k8s.io/utils/ptr"
)

var (
	gvrPVs            = corev1.SchemeGroupVersion.WithResource("persistentvolumes")
	gvrPVCs           = corev1.SchemeGroupVersion.WithResource("persistentvolumeclaims")
	gvrStorageClasses = storagev1.SchemeGroupVersion.WithResource("storageclasses")
)

const (
	defaultSCAnnotation     = "storageclass.kubernetes.io/is-default-class"
	betaDefaultSCAnnotation = "storageclass.beta.kubernetes.io/is-default-class"
	noProvisioner           = "kubernetes.io/no-provisioner"
	pvcProtection           = "kubernetes.io/pvc-protection"
	pvProtection            = "kubernetes.io/pv-protection"
	// DefaultStorageClass is the pre-installed class, as in kind.
	DefaultStorageClass = "standard"
	pvController        = "persistentvolume-controller"
)

func (c *Cluster) storageClass(name string) *storagev1.StorageClass {
	if name == "" {
		return nil
	}
	o, err := c.Store.Get(gvrStorageClasses, "", name)
	if err != nil {
		return nil
	}
	return o.(*storagev1.StorageClass)
}

// defaultStorageClass returns the newest class marked as default.
func (c *Cluster) defaultStorageClass() string {
	var best *storagev1.StorageClass
	for _, sc := range listTyped[*storagev1.StorageClass](c, gvrStorageClasses, "") {
		if sc.Annotations[defaultSCAnnotation] != "true" && sc.Annotations[betaDefaultSCAnnotation] != "true" {
			continue
		}
		if best == nil || best.CreationTimestamp.Before(&sc.CreationTimestamp) {
			best = sc
		}
	}
	if best == nil {
		return ""
	}
	return best.Name
}

func waitsForConsumer(sc *storagev1.StorageClass) bool {
	return sc != nil && ptr.Deref(sc.VolumeBindingMode, storagev1.VolumeBindingImmediate) == storagev1.VolumeBindingWaitForFirstConsumer
}

// claimNames returns the claims a pod uses, including those of ephemeral volumes.
func claimNames(p *corev1.Pod) []string {
	var out []string
	for _, v := range p.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			out = append(out, v.PersistentVolumeClaim.ClaimName)
		} else if v.Ephemeral != nil {
			out = append(out, p.Name+"-"+v.Name)
		}
	}
	return out
}

func (c *Cluster) claim(ns, name string) *corev1.PersistentVolumeClaim {
	o, err := c.Store.Get(gvrPVCs, ns, name)
	if err != nil {
		return nil
	}
	return o.(*corev1.PersistentVolumeClaim)
}

// claimsPending returns why the claims of a pod prevent scheduling.
func (c *Cluster) claimsPending(p *corev1.Pod) string {
	for _, name := range claimNames(p) {
		pvc := c.claim(p.Namespace, name)
		switch {
		case pvc == nil:
			return fmt.Sprintf("persistentvolumeclaim %q not found", name)
		case pvc.DeletionTimestamp != nil:
			return fmt.Sprintf("persistentvolumeclaim %q is being deleted", name)
		case pvc.Status.Phase != corev1.ClaimBound && !waitsForConsumer(c.storageClass(ptr.Deref(pvc.Spec.StorageClassName, ""))):
			return "pod has unbound immediate PersistentVolumeClaims"
		}
	}
	return ""
}

// volumeConflict checks the claims of a pod against one node.
func (c *Cluster) volumeConflict(p *corev1.Pod, n *corev1.Node) string {
	for _, name := range claimNames(p) {
		pvc := c.claim(p.Namespace, name)
		if pvc == nil {
			continue
		}
		if pvc.Spec.VolumeName != "" {
			if o, err := c.Store.Get(gvrPVs, "", pvc.Spec.VolumeName); err == nil && volumehelpers.CheckNodeAffinity(o.(*corev1.PersistentVolume), n.Labels) != nil {
				return "node(s) didn't match PersistentVolume's node affinity"
			}
			continue
		}
		sc := c.storageClass(ptr.Deref(pvc.Spec.StorageClassName, ""))
		if sc != nil && sc.Provisioner == noProvisioner && c.findPV(pvc, n) == nil {
			return "node(s) didn't find available persistent volumes to bind"
		}
	}
	return ""
}

// findPV returns the smallest available volume satisfying a claim.
func (c *Cluster) findPV(pvc *corev1.PersistentVolumeClaim, n *corev1.Node) *corev1.PersistentVolume {
	want := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	var best *corev1.PersistentVolume
	for _, pv := range listTyped[*corev1.PersistentVolume](c, gvrPVs, "") {
		if pv.DeletionTimestamp != nil {
			continue
		}
		ref := pv.Spec.ClaimRef
		mine := ref != nil && ref.Namespace == pvc.Namespace && ref.Name == pvc.Name && (ref.UID == "" || ref.UID == pvc.UID)
		if ref != nil && !mine {
			continue
		}
		if pvc.Spec.VolumeName != "" && pvc.Spec.VolumeName != pv.Name {
			continue
		}
		if pv.Spec.StorageClassName != ptr.Deref(pvc.Spec.StorageClassName, "") || ptr.Deref(pv.Spec.VolumeMode, corev1.PersistentVolumeFilesystem) != ptr.Deref(pvc.Spec.VolumeMode, corev1.PersistentVolumeFilesystem) {
			continue
		}
		if size := pv.Spec.Capacity[corev1.ResourceStorage]; size.Cmp(want) < 0 {
			continue
		}
		if slices.ContainsFunc(pvc.Spec.AccessModes, func(m corev1.PersistentVolumeAccessMode) bool { return !slices.Contains(pv.Spec.AccessModes, m) }) {
			continue
		}
		if s := pvc.Spec.Selector; s != nil {
			if sel, err := metav1.LabelSelectorAsSelector(s); err != nil || !sel.Matches(labels.Set(pv.Labels)) {
				continue
			}
		}
		if n != nil && volumehelpers.CheckNodeAffinity(pv, n.Labels) != nil {
			continue
		}
		if mine {
			return pv
		}
		if best == nil || pv.Spec.Capacity.Storage().Cmp(*best.Spec.Capacity.Storage()) < 0 {
			best = pv
		}
	}
	return best
}

func (c *Cluster) bind(pvc *corev1.PersistentVolumeClaim, pv *corev1.PersistentVolume) {
	prebound := pv.Spec.ClaimRef != nil
	pv.Spec.ClaimRef = &corev1.ObjectReference{Kind: "PersistentVolumeClaim", APIVersion: "v1", Namespace: pvc.Namespace, Name: pvc.Name, UID: pvc.UID, ResourceVersion: pvc.ResourceVersion}
	pv.Status.Phase = corev1.VolumeBound
	if !prebound {
		c.setAuto("PersistentVolume", pv, "claimRef")
		metav1.SetMetaDataAnnotation(&pv.ObjectMeta, "pv.kubernetes.io/bound-by-controller", "yes")
	}
	_, _ = c.Store.Update(gvrPVs, pv)
	if pvc.Spec.VolumeName == "" {
		pvc.Spec.VolumeName = pv.Name
		c.setAuto("PersistentVolumeClaim", pvc, "volumeName")
		metav1.SetMetaDataAnnotation(&pvc.ObjectMeta, "pv.kubernetes.io/bound-by-controller", "yes")
	}
	metav1.SetMetaDataAnnotation(&pvc.ObjectMeta, "pv.kubernetes.io/bind-completed", "yes")
	pvc.Status = corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound, AccessModes: pv.Spec.AccessModes, Capacity: corev1.ResourceList{corev1.ResourceStorage: pv.Spec.Capacity[corev1.ResourceStorage]}}
	_, _ = c.Store.Update(gvrPVCs, pvc)
}

// syncStorage binds claims, provisions volumes and reclaims released ones.
func (c *Cluster) syncStorage() {
	pods := listTyped[*corev1.Pod](c, gvrPods, "")
	node := func(pvc *corev1.PersistentVolumeClaim) (string, bool) {
		used := false
		for _, p := range pods {
			if p.Namespace == pvc.Namespace && activePod(p) && slices.Contains(claimNames(p), pvc.Name) {
				used = true
				if p.Spec.NodeName != "" {
					return p.Spec.NodeName, true
				}
			}
		}
		return "", used
	}
	for _, p := range pods {
		c.ensureEphemeralClaims(p)
	}
	for _, pvc := range listTyped[*corev1.PersistentVolumeClaim](c, gvrPVCs, "") {
		on, used := node(pvc)
		if pvc.DeletionTimestamp != nil {
			if !used && slices.Contains(pvc.Finalizers, pvcProtection) {
				pvc.Finalizers = slices.DeleteFunc(pvc.Finalizers, func(f string) bool { return f == pvcProtection })
				if len(pvc.Finalizers) == 0 {
					_ = c.delete(res("persistentvolumeclaims"), pvc, metav1.DeletePropagationBackground)
				} else {
					_, _ = c.Store.Update(gvrPVCs, pvc)
				}
			}
			continue
		}
		if pvc.Status.Phase == corev1.ClaimBound {
			c.resizeClaim(pvc)
			continue
		}
		class := ptr.Deref(pvc.Spec.StorageClassName, "")
		sc := c.storageClass(class)
		if waitsForConsumer(sc) && on == "" {
			c.claimEvent(pvc, corev1.EventTypeNormal, "WaitForFirstConsumer", "waiting for first consumer to be created before binding")
			continue
		}
		var n *corev1.Node
		if o, err := c.Store.Get(gvrNodes, "", on); err == nil {
			n = o.(*corev1.Node)
		}
		if pv := c.findPV(pvc, n); pv != nil {
			c.bind(pvc, pv)
			continue
		}
		switch {
		case pvc.Spec.VolumeName != "":
		case class == "":
			c.claimEvent(pvc, corev1.EventTypeNormal, "FailedBinding", "no persistent volumes available for this claim and no storage class is set")
		case sc == nil:
			c.claimEvent(pvc, corev1.EventTypeWarning, "ProvisioningFailed", fmt.Sprintf("storageclass.storage.k8s.io %q not found", class))
		case sc.Provisioner == noProvisioner:
			c.claimEvent(pvc, corev1.EventTypeNormal, "FailedBinding", "no persistent volumes available for this claim and no storage class is set")
		default:
			c.provision(pvc, sc, on)
		}
	}
	for _, pv := range listTyped[*corev1.PersistentVolume](c, gvrPVs, "") {
		c.reclaim(pv)
	}
}

func (c *Cluster) claimEvent(pvc *corev1.PersistentVolumeClaim, typ, reason, msg string) {
	k := "pvc/" + string(pvc.UID)
	now := c.Clock.Now()
	if last, ok := c.st.Scheduled[k]; ok && now.Sub(last) < 15*time.Second {
		return
	}
	c.st.Scheduled[k] = now
	c.recordEvent(pvc, "PersistentVolumeClaim", typ, reason, msg, pvController, "")
}

// provision creates a volume for a claim. Every provisioner except
// no-provisioner is assumed to work.
func (c *Cluster) provision(pvc *corev1.PersistentVolumeClaim, sc *storagev1.StorageClass, node string) {
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-" + string(pvc.UID), Annotations: map[string]string{"pv.kubernetes.io/provisioned-by": sc.Provisioner}},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:    corev1.ResourceList{corev1.ResourceStorage: pvc.Spec.Resources.Requests[corev1.ResourceStorage]},
			AccessModes: pvc.Spec.AccessModes, StorageClassName: sc.Name, VolumeMode: pvc.Spec.VolumeMode, MountOptions: sc.MountOptions,
			PersistentVolumeReclaimPolicy: ptr.Deref(sc.ReclaimPolicy, corev1.PersistentVolumeReclaimDelete),
		},
	}
	if strings.Contains(sc.Provisioner, "local") || strings.Contains(sc.Provisioner, "host") {
		pv.Spec.HostPath = &corev1.HostPathVolumeSource{Path: fmt.Sprintf("/var/local-path-provisioner/%s_%s_%s", pv.Name, pvc.Namespace, pvc.Name), Type: ptr.To(corev1.HostPathDirectoryOrCreate)}
		if node != "" {
			pv.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn, Values: []string{node}}}}}}}
		}
	} else {
		pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: sc.Provisioner, VolumeHandle: pv.Name}
	}
	if _, err := c.create(res("persistentvolumes"), pv, false); err != nil {
		return
	}
	c.setAuto("PersistentVolume", pv, "provisioned")
	if node != "" {
		metav1.SetMetaDataAnnotation(&pvc.ObjectMeta, "volume.kubernetes.io/selected-node", node)
	}
	metav1.SetMetaDataAnnotation(&pvc.ObjectMeta, "volume.kubernetes.io/storage-provisioner", sc.Provisioner)
	c.recordEvent(pvc, "PersistentVolumeClaim", corev1.EventTypeNormal, "Provisioning", fmt.Sprintf("External provisioner is provisioning volume for claim \"%s/%s\"", pvc.Namespace, pvc.Name), sc.Provisioner, "")
	c.recordEvent(pvc, "PersistentVolumeClaim", corev1.EventTypeNormal, "ProvisioningSucceeded", "Successfully provisioned volume "+pv.Name, sc.Provisioner, "")
	c.bind(pvc, pv)
}

func (c *Cluster) resizeClaim(pvc *corev1.PersistentVolumeClaim) {
	want := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	have := pvc.Status.Capacity[corev1.ResourceStorage]
	o, err := c.Store.Get(gvrPVs, "", pvc.Spec.VolumeName)
	if err != nil {
		if pvc.Status.Phase != corev1.ClaimLost {
			pvc.Status.Phase = corev1.ClaimLost
			_, _ = c.Store.Update(gvrPVCs, pvc)
			c.recordEvent(pvc, "PersistentVolumeClaim", corev1.EventTypeWarning, "ClaimLost", "Bound claim has lost its PersistentVolume. Data on the volume is lost!", pvController, "")
		}
		return
	}
	pv := o.(*corev1.PersistentVolume)
	if _, dynamic := pv.Annotations["pv.kubernetes.io/provisioned-by"]; !dynamic || want.Cmp(have) <= 0 {
		return
	}
	pv.Spec.Capacity = corev1.ResourceList{corev1.ResourceStorage: want}
	_, _ = c.Store.Update(gvrPVs, pv)
	pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: want}
	_, _ = c.Store.Update(gvrPVCs, pvc)
	c.recordEvent(pvc, "PersistentVolumeClaim", corev1.EventTypeNormal, "FileSystemResizeSuccessful", "MountVolume.NodeExpandVolume succeeded for volume \""+pv.Name+"\"", "kubelet", "")
}

func (c *Cluster) reclaim(pv *corev1.PersistentVolume) {
	ref := pv.Spec.ClaimRef
	var owner *corev1.PersistentVolumeClaim
	if ref != nil && ref.UID != "" {
		if owner = c.claim(ref.Namespace, ref.Name); owner != nil && owner.UID != ref.UID {
			owner = nil
		}
	}
	phase := corev1.VolumeAvailable
	switch {
	case owner != nil:
		phase = corev1.VolumeBound
	case ref != nil && ref.UID != "":
		switch pv.Spec.PersistentVolumeReclaimPolicy {
		case corev1.PersistentVolumeReclaimDelete:
			delete(c.st.Volumes, "pv/"+pv.Name)
			pv.Finalizers = nil
			_ = c.delete(res("persistentvolumes"), pv, metav1.DeletePropagationBackground)
			return
		case corev1.PersistentVolumeReclaimRecycle:
			delete(c.st.Volumes, "pv/"+pv.Name)
			pv.Spec.ClaimRef = nil
		default:
			phase = corev1.VolumeReleased
		}
	}
	if pv.DeletionTimestamp != nil && phase != corev1.VolumeBound {
		if pv.Finalizers = slices.DeleteFunc(pv.Finalizers, func(f string) bool { return f == pvProtection }); len(pv.Finalizers) == 0 {
			_ = c.delete(res("persistentvolumes"), pv, metav1.DeletePropagationBackground)
			return
		}
	}
	if pv.Status.Phase != phase {
		now := c.now()
		pv.Status.Phase, pv.Status.LastPhaseTransitionTime = phase, &now
	}
	_, _ = c.Store.Update(gvrPVs, pv)
}

// ensureEphemeralClaims creates the claims of generic ephemeral volumes.
func (c *Cluster) ensureEphemeralClaims(p *corev1.Pod) {
	for _, v := range p.Spec.Volumes {
		if v.Ephemeral == nil || v.Ephemeral.VolumeClaimTemplate == nil || c.claim(p.Namespace, p.Name+"-"+v.Name) != nil {
			continue
		}
		ref := controllerRef("Pod", p.Name, string(p.UID))
		ref.APIVersion = "v1"
		t := v.Ephemeral.VolumeClaimTemplate
		_, _ = c.create(res("persistentvolumeclaims"), &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: p.Name + "-" + v.Name, Namespace: p.Namespace,
			Labels: t.Labels, Annotations: t.Annotations, OwnerReferences: []metav1.OwnerReference{ref}}, Spec: t.Spec}, false)
	}
}
