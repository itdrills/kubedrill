package sim

import (
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

// Files is the content of a volume or of a container's writable layer. Keys
// are clean paths relative to the root, without a leading slash.
type Files struct {
	Entries map[string]*File `json:"entries,omitempty"`
	// Removed hides files of the image below this layer.
	Removed map[string]bool `json:"removed,omitempty"`
}

// File is a file or directory.
type File struct {
	Data []byte    `json:"data,omitempty"`
	Mode uint32    `json:"mode,omitempty"`
	Dir  bool      `json:"dir,omitempty"`
	Time time.Time `json:"time,omitzero"`
}

// fsOp is a change a background process makes at a future moment.
type fsOp struct {
	At   time.Time `json:"at"`
	Op   string    `json:"op"` // write, append, mkdir, remove, mode
	Path string    `json:"path"`
	Data []byte    `json:"data,omitempty"`
	Mode uint32    `json:"mode,omitempty"`
}

func (f *Files) clone() *Files {
	out := newFiles()
	for k, v := range f.Entries {
		c := *v
		out.Entries[k] = &c
	}
	for k := range f.Removed {
		if out.Removed == nil {
			out.Removed = map[string]bool{}
		}
		out.Removed[k] = true
	}
	return out
}

func newFiles() *Files { return &Files{Entries: map[string]*File{}} }

// mountPoint is a file tree visible below a path of the container.
type mountPoint struct {
	path string
	fs   *Files
	sub  string
	ro   bool
}

// view is the file system a container sees.
type view struct {
	mounts []mountPoint // longest path first, "/" last
	image  map[string]string
	uid    int64
	now    time.Time
	// rec collects the changes of a main process instead of applying them.
	rec *[]fsOp
}

const maxOps = 1500

func (v *view) record(op fsOp) {
	if v.rec != nil && len(*v.rec) < maxOps {
		*v.rec = append(*v.rec, op)
	}
}

// recorded returns a view on copies of all writable trees.
func (v *view) recorded() *view {
	out := *v
	out.rec = new([]fsOp)
	out.mounts = slices.Clone(v.mounts)
	copies := map[*Files]*Files{}
	for i := range out.mounts {
		m := &out.mounts[i]
		if copies[m.fs] == nil {
			copies[m.fs] = m.fs.clone()
		}
		m.fs = copies[m.fs]
	}
	return &out
}

// apply performs a recorded change.
func (v *view) apply(op fsOp) {
	v.uid, v.now = 0, op.At
	switch op.Op {
	case "write", "append":
		_ = v.write(op.Path, op.Data, op.Op == "append", op.At)
	case "mkdir":
		_ = v.mkdir(op.Path, op.At)
	case "remove":
		_ = v.remove(op.Path, op.At)
	case "mode":
		_ = v.chmod(op.Path, op.Mode, op.At)
	}
}

func (v *view) chmod(p string, mode uint32, at time.Time) string {
	if e := v.write(p, nil, true, at); e != "" {
		return e
	}
	v.stat(p).Mode = mode
	v.record(fsOp{At: at, Op: "mode", Path: p, Mode: mode})
	return ""
}

const (
	errNoEnt   = "No such file or directory"
	errIsDir   = "Is a directory"
	errNotDir  = "Not a directory"
	errReadFS  = "Read-only file system"
	errPerm    = "Permission denied"
	errExists  = "File exists"
	errNotZero = "Directory not empty"
)

func (v *view) locate(p string) (*mountPoint, string) {
	p = path.Clean("/" + p)
	for i := range v.mounts {
		m := &v.mounts[i]
		if p == m.path || m.path == "/" || strings.HasPrefix(p, m.path+"/") {
			return m, strings.TrimPrefix(path.Join("/", m.sub, strings.TrimPrefix(p, m.path)), "/")
		}
	}
	return &v.mounts[len(v.mounts)-1], strings.TrimPrefix(p, "/")
}

func (v *view) stat(p string) *File {
	p = path.Clean("/" + p)
	if p == "/" {
		return &File{Dir: true, Mode: 0o755}
	}
	m, rel := v.locate(p)
	if rel == "" {
		return &File{Dir: true, Mode: 0o777}
	}
	if f := m.fs.Entries[rel]; f != nil {
		return f
	}
	for k := range m.fs.Entries {
		if strings.HasPrefix(k, rel+"/") {
			return &File{Dir: true, Mode: 0o755}
		}
	}
	if m.path == "/" {
		for k, d := range v.image {
			if m.fs.Removed[strings.TrimPrefix(k, "/")] {
				continue
			}
			if k == p {
				mode := uint32(0o644)
				if strings.Contains(p, "/bin/") {
					mode = 0o755
				}
				return &File{Data: []byte(d), Mode: mode, Dir: strings.HasSuffix(k, "/")}
			}
			if strings.HasPrefix(k, p+"/") {
				return &File{Dir: true, Mode: 0o755}
			}
		}
	}
	for _, o := range v.mounts {
		if strings.HasPrefix(o.path, p+"/") {
			return &File{Dir: true, Mode: 0o755}
		}
	}
	return nil
}

func (v *view) read(p string) ([]byte, string) {
	f := v.stat(p)
	switch {
	case f == nil:
		return nil, errNoEnt
	case f.Dir:
		return nil, errIsDir
	case v.uid != 0 && f.Mode != 0 && f.Mode&0o44 == 0:
		return nil, errPerm
	}
	return f.Data, ""
}

// list returns the names in a directory.
func (v *view) list(p string) []string {
	p = path.Clean("/" + p)
	prefix := p + "/"
	if p == "/" {
		prefix = "/"
	}
	seen := map[string]bool{}
	add := func(full string) {
		if rest, ok := strings.CutPrefix(full, prefix); ok && rest != "" {
			name, _, _ := strings.Cut(rest, "/")
			seen[name] = true
		}
	}
	m, rel := v.locate(p)
	for k := range m.fs.Entries {
		if rel == "" {
			add(prefix + k)
		} else if r, ok := strings.CutPrefix(k, rel+"/"); ok {
			add(prefix + r)
		}
	}
	if m.path == "/" {
		for k := range v.image {
			if !m.fs.Removed[strings.TrimPrefix(k, "/")] {
				add(k)
			}
		}
	}
	for _, o := range v.mounts {
		add(o.path)
	}
	return sortedKeys(seen)
}

func (v *view) writable(p string) (*mountPoint, string, string) {
	m, rel := v.locate(p)
	if m.ro {
		return nil, "", errReadFS
	}
	if v.uid != 0 && m.path == "/" && !strings.HasPrefix(path.Clean("/"+p)+"/", "/tmp/") && !strings.HasPrefix(path.Clean("/"+p), "/dev/") {
		return nil, "", errPerm
	}
	return m, rel, ""
}

func (v *view) write(p string, data []byte, appendTo bool, at time.Time) string {
	if parent := v.stat(path.Dir(path.Clean("/" + p))); parent == nil {
		return errNoEnt
	} else if !parent.Dir {
		return errNotDir
	}
	if f := v.stat(p); f != nil && f.Dir {
		return errIsDir
	}
	m, rel, e := v.writable(p)
	if e != "" {
		return e
	}
	f := m.fs.Entries[rel]
	if f == nil {
		f = &File{Mode: 0o644}
		if old := v.stat(p); old != nil {
			f.Data, f.Mode = slices.Clone(old.Data), old.Mode
		}
		if m.fs.Entries == nil {
			m.fs.Entries = map[string]*File{}
		}
		m.fs.Entries[rel] = f
	}
	f.Time = at
	op := "write"
	if appendTo {
		op = "append"
		f.Data = append(f.Data, data...)
	} else {
		f.Data = slices.Clone(data)
	}
	v.record(fsOp{At: at, Op: op, Path: p, Data: slices.Clone(data)})
	return ""
}

func (v *view) mkdir(p string, at time.Time) string {
	if v.stat(p) != nil {
		return errExists
	}
	if v.stat(path.Dir(path.Clean("/"+p))) == nil {
		return errNoEnt
	}
	m, rel, e := v.writable(p)
	if e != "" {
		return e
	}
	if m.fs.Entries == nil {
		m.fs.Entries = map[string]*File{}
	}
	m.fs.Entries[rel] = &File{Dir: true, Mode: 0o755, Time: at}
	v.record(fsOp{At: at, Op: "mkdir", Path: p})
	return ""
}

func (v *view) remove(p string, at time.Time) string {
	if v.stat(p) == nil {
		return errNoEnt
	}
	m, rel, e := v.writable(p)
	if e != "" {
		return e
	}
	if rel == "" {
		return "Device or resource busy"
	}
	for k := range m.fs.Entries {
		if k == rel || strings.HasPrefix(k, rel+"/") {
			delete(m.fs.Entries, k)
		}
	}
	if m.path == "/" {
		for k := range v.image {
			k = strings.TrimPrefix(k, "/")
			if k == rel || strings.HasPrefix(k, rel+"/") {
				if m.fs.Removed == nil {
					m.fs.Removed = map[string]bool{}
				}
				m.fs.Removed[k] = true
			}
		}
	}
	v.record(fsOp{At: at, Op: "remove", Path: p})
	return ""
}

// ---------------------------------------------------------------------------
// Building the view of a container

func keyItems(all map[string][]byte, items []corev1.KeyToPath, mode int32, fs *Files) {
	put := func(p string, d []byte, m int32) {
		fs.Entries[p] = &File{Data: d, Mode: uint32(m)}
	}
	if len(items) == 0 {
		for k, d := range all {
			put(k, d, mode)
		}
		return
	}
	for _, it := range items {
		if d, ok := all[it.Key]; ok {
			put(it.Path, d, ptr.Deref(it.Mode, mode))
		}
	}
}

func configData(cm *corev1.ConfigMap) map[string][]byte {
	out := map[string][]byte{}
	for k, v := range cm.Data {
		out[k] = []byte(v)
	}
	for k, v := range cm.BinaryData {
		out[k] = v
	}
	return out
}

func (c *Cluster) volumeFiles(pod *corev1.Pod, rt *podRT, name string) (*Files, bool) {
	var vol *corev1.Volume
	for i := range pod.Spec.Volumes {
		if pod.Spec.Volumes[i].Name == name {
			vol = &pod.Spec.Volumes[i]
		}
	}
	persistent := func(key string) *Files {
		if c.st.Volumes == nil {
			c.st.Volumes = map[string]*Files{}
		}
		if c.st.Volumes[key] == nil {
			c.st.Volumes[key] = newFiles()
		}
		return c.st.Volumes[key]
	}
	pv := func(claim string) *Files {
		if pvc := c.claim(pod.Namespace, claim); pvc != nil && pvc.Spec.VolumeName != "" {
			return persistent("pv/" + pvc.Spec.VolumeName)
		}
		return newFiles()
	}
	cm := func(n string, items []corev1.KeyToPath, mode int32, fs *Files) {
		if o, err := c.Store.Get(gvrConfigMaps, pod.Namespace, n); err == nil {
			keyItems(configData(o.(*corev1.ConfigMap)), items, mode, fs)
		}
	}
	secret := func(n string, items []corev1.KeyToPath, mode int32, fs *Files) {
		if o, err := c.Store.Get(gvrSecrets, pod.Namespace, n); err == nil {
			keyItems(o.(*corev1.Secret).Data, items, mode, fs)
		}
	}
	downward := func(items []corev1.DownwardAPIVolumeFile, fs *Files) {
		for _, it := range items {
			val := ""
			if it.FieldRef != nil {
				val = c.fieldRef(pod, rt, it.FieldRef.FieldPath)
			} else if it.ResourceFieldRef != nil {
				val = c.resourceRef(pod, nil, it.ResourceFieldRef)
			}
			fs.Entries[it.Path] = &File{Data: []byte(val), Mode: uint32(ptr.Deref(it.Mode, 0o644))}
		}
	}
	fs := newFiles()
	switch {
	case vol == nil:
	case vol.ConfigMap != nil:
		cm(vol.ConfigMap.Name, vol.ConfigMap.Items, ptr.Deref(vol.ConfigMap.DefaultMode, 0o644), fs)
		return fs, true
	case vol.Secret != nil:
		secret(vol.Secret.SecretName, vol.Secret.Items, ptr.Deref(vol.Secret.DefaultMode, 0o644), fs)
		return fs, true
	case vol.DownwardAPI != nil:
		downward(vol.DownwardAPI.Items, fs)
		return fs, true
	case vol.Projected != nil:
		mode := ptr.Deref(vol.Projected.DefaultMode, 0o644)
		for _, s := range vol.Projected.Sources {
			switch {
			case s.ConfigMap != nil:
				cm(s.ConfigMap.Name, s.ConfigMap.Items, mode, fs)
			case s.Secret != nil:
				secret(s.Secret.Name, s.Secret.Items, mode, fs)
			case s.DownwardAPI != nil:
				downward(s.DownwardAPI.Items, fs)
			case s.ServiceAccountToken != nil:
				if rt.Token == "" {
					if o, err := c.Store.Get(gvrSAs, pod.Namespace, pod.Spec.ServiceAccountName); err == nil {
						var aud []string
						if s.ServiceAccountToken.Audience != "" {
							aud = []string{s.ServiceAccountToken.Audience}
						}
						rt.Token, _ = c.token(o.(*corev1.ServiceAccount), pod, aud, 365*24*time.Hour)
					}
				}
				fs.Entries[s.ServiceAccountToken.Path] = &File{Data: []byte(rt.Token), Mode: 0o644}
			}
		}
		return fs, true
	case vol.PersistentVolumeClaim != nil:
		return pv(vol.PersistentVolumeClaim.ClaimName), vol.PersistentVolumeClaim.ReadOnly
	case vol.Ephemeral != nil:
		return pv(pod.Name + "-" + vol.Name), false
	case vol.HostPath != nil:
		fs := persistent("host/" + pod.Spec.NodeName + path.Clean("/"+vol.HostPath.Path))
		if len(fs.Entries) == 0 {
			c.hostFiles(pod.Spec.NodeName, path.Clean("/"+vol.HostPath.Path), fs)
		}
		return fs, false
	default:
		if rt.Volumes == nil {
			rt.Volumes = map[string]*Files{}
		}
		if rt.Volumes[name] == nil {
			rt.Volumes[name] = newFiles()
		}
		return rt.Volumes[name], false
	}
	return fs, false
}

// hostFiles seeds the few node paths learners look at.
func (c *Cluster) hostFiles(node, dir string, fs *Files) {
	host := map[string]string{"etc/hostname": node + "\n", "etc/kubernetes/manifests/.keep": "", "var/log/pods/.keep": ""}
	for p, d := range host {
		if rel, ok := strings.CutPrefix("/"+p, strings.TrimSuffix(dir, "/")+"/"); ok {
			fs.Entries[rel] = &File{Data: []byte(d), Mode: 0o644}
		}
	}
}

func (c *Cluster) containerView(pod *corev1.Pod, rt *podRT, ct *ctrRT, spec *corev1.Container) *view {
	if ct.FS == nil {
		ct.FS = newFiles()
	}
	v := &view{image: c.imageFiles(pod, rt, spec), now: c.Clock.Now(), uid: runAsUser(pod, spec)}
	for _, m := range spec.VolumeMounts {
		fs, ro := c.volumeFiles(pod, rt, m.Name)
		sub := m.SubPath
		if m.SubPathExpr != "" {
			env, _ := c.resolveEnv(pod, spec)
			sub = expandRefs(m.SubPathExpr, env)
		}
		if sub != "" && !ro && fs.Entries[sub] == nil && !strings.Contains(path.Base(sub), ".") {
			fs.Entries[path.Clean(sub)] = &File{Dir: true, Mode: 0o755}
		}
		v.mounts = append(v.mounts, mountPoint{path: path.Clean("/" + m.MountPath), fs: fs, sub: sub, ro: ro || m.ReadOnly})
	}
	sort.SliceStable(v.mounts, func(i, j int) bool { return len(v.mounts[i].path) > len(v.mounts[j].path) })
	rootRO := spec.SecurityContext != nil && ptr.Deref(spec.SecurityContext.ReadOnlyRootFilesystem, false)
	v.mounts = append(v.mounts, mountPoint{path: "/", fs: ct.FS, ro: rootRO})
	return v
}

func runAsUser(pod *corev1.Pod, spec *corev1.Container) int64 {
	if s := spec.SecurityContext; s != nil && s.RunAsUser != nil {
		return *s.RunAsUser
	}
	if s := pod.Spec.SecurityContext; s != nil && s.RunAsUser != nil {
		return *s.RunAsUser
	}
	return profileOf(spec.Image).UID
}

func podHostname(pod *corev1.Pod) string {
	switch {
	case pod.Spec.HostNetwork:
		return pod.Spec.NodeName
	case pod.Spec.Hostname != "":
		return pod.Spec.Hostname
	}
	return pod.Name
}

func (c *Cluster) imageFiles(pod *corev1.Pod, rt *podRT, spec *corev1.Container) map[string]string {
	p := profileOf(spec.Image)
	host := podHostname(pod)
	out := map[string]string{
		"/bin/": "", "/dev/": "", "/etc/": "", "/proc/": "", "/root/": "", "/sys/": "", "/tmp/": "", "/usr/bin/": "", "/var/log/": "", "/var/run/": "", "/home/": "", "/opt/": "", "/mnt/": "",
		"/dev/null":     "",
		"/etc/hostname": host + "\n",
		"/etc/passwd":   "root:x:0:0:root:/root:/bin/sh\nnobody:x:65534:65534:nobody:/home:/bin/false\n",
		"/etc/group":    "root:x:0:\nnobody:x:65534:\n",
	}
	hosts := "# Kubernetes-managed hosts file.\n127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\nfe00::0\tip6-localnet\nfe00::0\tip6-mcastprefix\nfe00::1\tip6-allnodes\nfe00::2\tip6-allrouters\n"
	fqdn := host
	if pod.Spec.Subdomain != "" {
		fqdn = host + "." + pod.Spec.Subdomain + "." + pod.Namespace + ".svc.cluster.local\t" + host
	}
	hosts += rt.IP + "\t" + fqdn + "\n"
	if len(pod.Spec.HostAliases) > 0 {
		hosts += "\n# Entries added by HostAliases.\n"
		for _, a := range pod.Spec.HostAliases {
			hosts += a.IP + "\t" + strings.Join(a.Hostnames, "\t") + "\n"
		}
	}
	out["/etc/hosts"] = hosts
	resolv := ""
	if pod.Spec.DNSPolicy == corev1.DNSClusterFirst || pod.Spec.DNSPolicy == corev1.DNSClusterFirstWithHostNet {
		resolv = fmt.Sprintf("search %s.svc.cluster.local svc.cluster.local cluster.local\nnameserver 10.96.0.10\noptions ndots:5\n", pod.Namespace)
	} else if pod.Spec.DNSPolicy == corev1.DNSDefault {
		resolv = "nameserver 172.18.0.1\noptions ndots:0\n"
	}
	if d := pod.Spec.DNSConfig; d != nil {
		for _, s := range d.Nameservers {
			resolv += "nameserver " + s + "\n"
		}
		if len(d.Searches) > 0 {
			resolv += "search " + strings.Join(d.Searches, " ") + "\n"
		}
		for _, o := range d.Options {
			resolv += "options " + o.Name
			if o.Value != nil {
				resolv += ":" + *o.Value
			}
			resolv += "\n"
		}
	}
	out["/etc/resolv.conf"] = resolv
	for k, d := range p.Files {
		out[k] = d
	}
	return out
}

// expandRefs replaces $(VAR) references like the kubelet.
func expandRefs(s string, env map[string]string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		if s[i+1] == '$' {
			b.WriteByte('$')
			i++
			continue
		}
		if s[i+1] == '(' {
			if end := strings.IndexByte(s[i:], ')'); end > 0 {
				name := s[i+2 : i+end]
				if v, ok := env[name]; ok {
					b.WriteString(v)
				} else {
					b.WriteString("$(" + name + ")")
				}
				i += end
				continue
			}
		}
		b.WriteByte('$')
	}
	return b.String()
}
