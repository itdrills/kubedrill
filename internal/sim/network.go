package sim

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

// The simulated cluster network: DNS, Services, NetworkPolicies and the HTTP
// answers of simulated servers. There is no route to the outside world.

var gvrNetpols = networkingv1.SchemeGroupVersion.WithResource("networkpolicies")

type netErr string

const (
	netOK      netErr = ""
	netResolve netErr = "resolve"
	netDNS     netErr = "dns timeout"
	netRefused netErr = "refused"
	netTimeout netErr = "timeout"
)

// target is the process a connection reaches.
type target struct {
	pod  *corev1.Pod
	rt   *podRT
	ct   *ctrRT
	spec *corev1.Container
	port int32
	api  bool
}

func selects(sel *metav1.LabelSelector, l map[string]string) bool {
	s, err := metav1.LabelSelectorAsSelector(sel)
	return err == nil && s.Matches(labels.Set(l))
}

func (c *Cluster) nsLabels(ns string) map[string]string {
	if o, err := c.Store.Get(gvrNamespaces, "", ns); err == nil {
		return o.(*corev1.Namespace).Labels
	}
	return nil
}

func (c *Cluster) peerMatches(peers []networkingv1.NetworkPolicyPeer, polNS string, other *corev1.Pod, ip string) bool {
	if len(peers) == 0 {
		return true
	}
	for _, pr := range peers {
		if pr.IPBlock != nil {
			_, n, err := net.ParseCIDR(pr.IPBlock.CIDR)
			addr := net.ParseIP(ip)
			if err != nil || addr == nil || !n.Contains(addr) {
				continue
			}
			if !slices.ContainsFunc(pr.IPBlock.Except, func(e string) bool {
				_, x, err := net.ParseCIDR(e)
				return err == nil && x.Contains(addr)
			}) {
				return true
			}
			continue
		}
		if other == nil {
			continue
		}
		nsOK := other.Namespace == polNS
		if pr.NamespaceSelector != nil {
			nsOK = selects(pr.NamespaceSelector, c.nsLabels(other.Namespace))
		}
		if nsOK && (pr.PodSelector == nil || selects(pr.PodSelector, other.Labels)) {
			return true
		}
	}
	return false
}

func portMatches(ports []networkingv1.NetworkPolicyPort, dst *corev1.Pod, port int32, proto corev1.Protocol) bool {
	if len(ports) == 0 {
		return true
	}
	for _, pp := range ports {
		if ptr.Deref(pp.Protocol, corev1.ProtocolTCP) != proto {
			continue
		}
		switch {
		case pp.Port == nil:
			return true
		case pp.Port.Type == intstr.Int:
			if port == pp.Port.IntVal || pp.EndPort != nil && port >= pp.Port.IntVal && port <= *pp.EndPort {
				return true
			}
		case dst != nil:
			for _, ct := range dst.Spec.Containers {
				for _, cp := range ct.Ports {
					if cp.Name == pp.Port.StrVal && cp.ContainerPort == port {
						return true
					}
				}
			}
		}
	}
	return false
}

// policyAllows evaluates all NetworkPolicies for one connection.
func (c *Cluster) policyAllows(src, dst *corev1.Pod, srcIP, dstIP string, port int32, proto corev1.Protocol) bool {
	check := func(self *corev1.Pod, typ networkingv1.PolicyType, other *corev1.Pod, otherIP string) bool {
		if self == nil || self.Spec.HostNetwork {
			return true
		}
		isolated := false
		for _, np := range listTyped[*networkingv1.NetworkPolicy](c, gvrNetpols, self.Namespace) {
			if !selects(&np.Spec.PodSelector, self.Labels) || !slices.Contains(np.Spec.PolicyTypes, typ) {
				continue
			}
			isolated = true
			if typ == networkingv1.PolicyTypeIngress {
				for _, r := range np.Spec.Ingress {
					if c.peerMatches(r.From, np.Namespace, other, otherIP) && portMatches(r.Ports, self, port, proto) {
						return true
					}
				}
			} else {
				for _, r := range np.Spec.Egress {
					if c.peerMatches(r.To, np.Namespace, other, otherIP) && portMatches(r.Ports, other, port, proto) {
						return true
					}
				}
			}
		}
		return !isolated
	}
	if src != nil && dst != nil && src.UID == dst.UID {
		return true
	}
	return check(src, networkingv1.PolicyTypeEgress, dst, dstIP) && check(dst, networkingv1.PolicyTypeIngress, src, srcIP)
}

func (c *Cluster) podByIP(ip string) *corev1.Pod {
	for _, p := range listTyped[*corev1.Pod](c, gvrPods, "") {
		if p.Status.PodIP == ip && !p.Spec.HostNetwork && activePod(p) {
			return p
		}
	}
	return nil
}

// listener finds the container of a pod that listens on a port.
func (c *Cluster) listener(pod *corev1.Pod, port int32) (*target, netErr) {
	rt := c.st.Pods[string(pod.UID)]
	if rt == nil {
		return nil, netTimeout
	}
	for _, list := range [][]corev1.Container{pod.Spec.Containers, pod.Spec.InitContainers} {
		for i := range list {
			for _, ct := range rt.Containers {
				if ct.Name == list[i].Name && ct.Phase == cRunning && slices.Contains(ct.Plan.Ports, port) {
					return &target{pod: pod, rt: rt, ct: ct, spec: &list[i], port: port}, netOK
				}
			}
		}
	}
	return nil, netRefused
}

// connect follows a connection from a pod (nil: from outside) to an IP.
func (c *Cluster) connect(src *corev1.Pod, ip string, port int32, proto corev1.Protocol) (*target, netErr) {
	srcIP := ""
	if src != nil {
		srcIP = src.Status.PodIP
		if strings.HasPrefix(ip, "127.") {
			return c.listener(src, port)
		}
	}
	toPod := func(dst *corev1.Pod, port int32) (*target, netErr) {
		if !c.policyAllows(src, dst, srcIP, dst.Status.PodIP, port, proto) {
			return nil, netTimeout
		}
		return c.listener(dst, port)
	}
	toService := func(svc *corev1.Service, sp corev1.ServicePort) (*target, netErr) {
		o, err := c.Store.Get(gvrEndpoints, svc.Namespace, svc.Name)
		if err != nil {
			return nil, netRefused
		}
		type back struct {
			ip   string
			port int32
		}
		var backs []back
		for _, ss := range o.(*corev1.Endpoints).Subsets {
			for _, ep := range ss.Ports {
				if ep.Name != sp.Name || ep.Protocol != proto {
					continue
				}
				for _, a := range ss.Addresses {
					backs = append(backs, back{a.IP, ep.Port})
				}
			}
		}
		if len(backs) == 0 {
			return nil, netRefused
		}
		b := backs[int(c.next())%len(backs)]
		if svc.Name == "kubernetes" && svc.Namespace == "default" {
			if !c.policyAllows(src, nil, srcIP, b.ip, b.port, proto) {
				return nil, netTimeout
			}
			return &target{api: true, port: b.port}, netOK
		}
		if dst := c.podByIP(b.ip); dst != nil {
			return toPod(dst, b.port)
		}
		return nil, netTimeout
	}
	if dst := c.podByIP(ip); dst != nil {
		return toPod(dst, port)
	}
	for _, svc := range listTyped[*corev1.Service](c, gvrServices, "") {
		if svc.Spec.ClusterIP != ip {
			continue
		}
		for _, sp := range svc.Spec.Ports {
			if sp.Port == port && sp.Protocol == proto {
				return toService(svc, sp)
			}
		}
		return nil, netTimeout
	}
	for _, n := range listTyped[*corev1.Node](c, gvrNodes, "") {
		if nodeIP(n) != ip {
			continue
		}
		if port == 6443 && isControlPlane(n) {
			return &target{api: true, port: port}, netOK
		}
		for _, svc := range listTyped[*corev1.Service](c, gvrServices, "") {
			for _, sp := range svc.Spec.Ports {
				if sp.NodePort == port && port != 0 && sp.Protocol == proto {
					return toService(svc, sp)
				}
			}
		}
		for _, p := range listTyped[*corev1.Pod](c, gvrPods, "") {
			if p.Spec.NodeName != n.Name || !activePod(p) {
				continue
			}
			if p.Spec.HostNetwork {
				if t, e := c.listener(p, port); e == netOK {
					return t, e
				}
				continue
			}
			for _, ct := range p.Spec.Containers {
				for _, cp := range ct.Ports {
					if cp.HostPort == port && port != 0 {
						return toPod(p, cp.ContainerPort)
					}
				}
			}
		}
		return nil, netRefused
	}
	return nil, netTimeout
}

func nodeIP(n *corev1.Node) string {
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			return a.Address
		}
	}
	return ""
}

func isControlPlane(n *corev1.Node) bool {
	_, ok := n.Labels["node-role.kubernetes.io/control-plane"]
	return ok
}

// ---------------------------------------------------------------------------
// DNS

const clusterDomain = "cluster.local"

// lookupName answers a fully qualified cluster name.
func (c *Cluster) lookupName(fqdn string) ([]string, string, bool) {
	name, ok := strings.CutSuffix(strings.TrimSuffix(fqdn, "."), "."+clusterDomain)
	if !ok {
		return nil, "", false
	}
	parts := strings.Split(name, ".")
	n := len(parts)
	if n < 3 {
		return nil, "", false
	}
	if parts[n-1] == "pod" && n == 3 {
		if ip := net.ParseIP(strings.ReplaceAll(parts[0], "-", ".")); ip != nil {
			return []string{ip.String()}, "", true
		}
		return nil, "", false
	}
	if parts[n-1] != "svc" {
		return nil, "", false
	}
	o, err := c.Store.Get(gvrServices, parts[n-2], parts[n-3])
	if err != nil {
		return nil, "", false
	}
	svc := o.(*corev1.Service)
	if svc.Spec.Type == corev1.ServiceTypeExternalName {
		return nil, svc.Spec.ExternalName, n == 3
	}
	if svc.Spec.ClusterIP != corev1.ClusterIPNone {
		return []string{svc.Spec.ClusterIP}, "", n == 3
	}
	var ips []string
	for _, p := range listTyped[*corev1.Pod](c, gvrPods, svc.Namespace) {
		if len(svc.Spec.Selector) == 0 || !selects(&metav1.LabelSelector{MatchLabels: svc.Spec.Selector}, p.Labels) || p.Status.PodIP == "" || !podReady(p) && !svc.Spec.PublishNotReadyAddresses {
			continue
		}
		if n == 3 || n == 4 && podHostname(p) == parts[0] && p.Spec.Subdomain == svc.Name {
			ips = append(ips, p.Status.PodIP)
		}
	}
	return ips, "", len(ips) > 0
}

type answer struct {
	name  string
	ips   []string
	cname string
}

// resolve looks a name up like the resolver library of a container.
func (p *process) resolve(name string) (answer, netErr) {
	p.waits = true
	if ip := net.ParseIP(name); ip != nil {
		return answer{name, []string{name}, ""}, netOK
	}
	hosts, _ := p.v.read("/etc/hosts")
	for _, l := range lines(hosts) {
		if f := strings.Fields(l); len(f) > 1 && slices.Contains(f[1:], name) && !strings.Contains(f[0], ":") {
			return answer{name, f[:1], ""}, netOK
		}
	}
	conf, _ := p.v.read("/etc/resolv.conf")
	var search []string
	ndots, cluster := 1, false
	for _, l := range lines(conf) {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "search":
			search = append(search, f[1:]...)
		case "nameserver":
			cluster = cluster || f[1] == "10.96.0.10"
		case "options":
			for _, o := range f[1:] {
				if v, ok := strings.CutPrefix(o, "ndots:"); ok {
					ndots, _ = strconv.Atoi(v)
				}
			}
		}
	}
	if !cluster {
		return answer{}, netResolve
	}
	if e := p.dnsReachable(); e != netOK {
		return answer{}, netDNS
	}
	var try []string
	if strings.HasSuffix(name, ".") {
		try = []string{name}
	} else {
		for _, s := range search {
			try = append(try, name+"."+s)
		}
		if strings.Count(name, ".") >= ndots {
			try = append([]string{name}, try...)
		} else {
			try = append(try, name)
		}
	}
	for _, t := range try {
		if ips, cname, ok := p.c.lookupName(t); ok {
			return answer{strings.TrimSuffix(t, "."), ips, cname}, netOK
		}
	}
	return answer{}, netResolve
}

func (p *process) dnsReachable() netErr {
	_, e := p.c.connect(p.pod, "10.96.0.10", 53, corev1.ProtocolUDP)
	return e
}

// ---------------------------------------------------------------------------
// HTTP

type httpResponse struct {
	code   int
	server string
	typ    string
	body   string
	header [][2]string
}

var httpStatus = map[int]string{200: "OK", 301: "Moved Permanently", 302: "Moved Temporarily", 400: "Bad Request", 401: "Unauthorized", 403: "Forbidden", 404: "Not Found", 500: "Internal Server Error", 502: "Bad Gateway", 503: "Service Temporarily Unavailable"}

func nginxError(code int) httpResponse {
	return httpResponse{code: code, server: "nginx/1.27.3", typ: "text/html", body: fmt.Sprintf("<html>\r\n<head><title>%d %s</title></head>\r\n<body>\r\n<center><h1>%d %s</h1></center>\r\n<hr><center>nginx/1.27.3</center>\r\n</body>\r\n</html>\r\n", code, httpStatus[code], code, httpStatus[code])}
}

func contentType(p string) string {
	switch path.Ext(p) {
	case ".html", "":
		return "text/html"
	case ".json":
		return "application/json"
	case ".css":
		return "text/css"
	case ".js":
		return "application/javascript"
	}
	return "text/plain"
}

// answer lets the simulated server in a container answer a request.
func (c *Cluster) answer(t *target, src *corev1.Pod, method, host, uri string) httpResponse {
	p := &process{c: c, pod: t.pod, rt: t.rt, ct: t.ct, spec: t.spec, v: c.containerView(t.pod, t.rt, t.ct, t.spec), cwd: "/"}
	file, _, _ := strings.Cut(uri, "?")
	files := func(root string) httpResponse {
		full := path.Join(root, file)
		if st := p.v.stat(full); st != nil && st.Dir {
			if full = path.Join(full, "index.html"); p.v.stat(full) == nil {
				return nginxError(403)
			}
		}
		d, e := p.v.read(full)
		switch e {
		case "":
			return httpResponse{code: 200, server: "nginx/1.27.3", typ: contentType(full), body: string(d)}
		case errPerm:
			return nginxError(403)
		}
		return nginxError(404)
	}
	plain := func(code int, s string) httpResponse {
		return httpResponse{code: code, typ: "text/plain; charset=utf-8", body: s}
	}
	prof := profileOf(t.spec.Image)
	srcIP := "172.18.0.1"
	if src != nil {
		srcIP = src.Status.PodIP
	}
	switch t.ct.Plan.Server {
	case "nginx":
		conf := p.nginxConfig()
		if m := regexp.MustCompile(`location\s+(?:=\s*)?(\S+)\s*\{[^}]*?return\s+(\d+)(?:\s+['"]?([^'";]*)['"]?)?;`).FindAllStringSubmatch(conf, -1); m != nil {
			for _, x := range m {
				if strings.HasPrefix(file, x[1]) {
					code, _ := strconv.Atoi(x[2])
					return plain(code, unescape(x[3]))
				}
			}
		}
		r := files(t.ct.Plan.Root)
		c.accessLog(t, fmt.Sprintf("%s - - [%s] \"%s %s HTTP/1.1\" %d %d \"-\" \"-\" \"-\"", srcIP, c.Clock.Now().UTC().Format("02/Jan/2006:15:04:05 +0000"), method, uri, r.code, len(r.body)))
		return r
	case "httpd", "busybox-httpd", "python":
		r := files(t.ct.Plan.Root)
		r.server = map[string]string{"httpd": "Apache/2.4.62 (Unix)", "python": "SimpleHTTP/0.6 Python/3.12"}[t.ct.Plan.Server]
		if r.code != 200 {
			r.body = fmt.Sprintf("<!DOCTYPE HTML PUBLIC \"-//IETF//DTD HTML 2.0//EN\">\n<html><head>\n<title>%d %s</title>\n</head><body>\n<h1>%s</h1>\n</body></html>\n", r.code, httpStatus[r.code], httpStatus[r.code])
		}
		return r
	case "http-echo":
		return plain(200, t.ct.Plan.Text+"\n")
	case "agnhost":
		switch strings.Trim(file, "/") {
		case "hostname":
			return plain(200, podHostname(t.pod))
		case "healthz", "healthy", "readyz":
			return plain(200, "")
		case "clientip":
			return plain(200, srcIP+":40000")
		}
		return plain(200, fmt.Sprintf("NOW: %s", c.Clock.Now().UTC().Format("2006-01-02 15:04:05 -0700 MST")))
	case "whoami":
		return plain(200, fmt.Sprintf("Hostname: %s\nIP: 127.0.0.1\nIP: %s\nRemoteAddr: %s:40000\n%s %s HTTP/1.1\nHost: %s\n", podHostname(t.pod), t.rt.IP, srcIP, method, uri, host))
	case "ingress-nginx":
		return c.route(t, method, host, uri, file)
	}
	if len(prof.HealthPaths) > 0 && !slices.Contains(prof.HealthPaths, file) {
		return plain(404, "404 page not found\n")
	}
	if prof == defaultProfile || prof.Simulated {
		return plain(200, "Hello from "+podHostname(t.pod)+" (simulated response of "+t.spec.Image+")\n")
	}
	return httpResponse{code: 0}
}

// route is the simulated ingress-nginx: it forwards by host and path.
func (c *Cluster) route(t *target, method, host, uri, file string) httpResponse {
	host, _, _ = strings.Cut(host, ":")
	var best *networkingv1.IngressBackend
	ns, bestLen := "", -1
	for _, ing := range listTyped[*networkingv1.Ingress](c, gvrIngresses, "") {
		if !c.servedByController(ing) {
			continue
		}
		for _, r := range ing.Spec.Rules {
			wild := strings.HasPrefix(r.Host, "*.") && strings.HasSuffix(host, r.Host[1:]) && strings.Count(host, ".") == strings.Count(r.Host, ".")
			if r.HTTP == nil || r.Host != "" && r.Host != host && !wild {
				continue
			}
			for i := range r.HTTP.Paths {
				pt := &r.HTTP.Paths[i]
				pre := strings.TrimSuffix(pt.Path, "/")
				ok := file == pt.Path || ptr.Deref(pt.PathType, networkingv1.PathTypePrefix) != networkingv1.PathTypeExact && (file == pre || strings.HasPrefix(file, pre+"/"))
				if ok && len(pt.Path) > bestLen {
					best, ns, bestLen = &pt.Backend, ing.Namespace, len(pt.Path)
					if to := ing.Annotations["nginx.ingress.kubernetes.io/rewrite-target"]; to == "/" {
						uri = "/"
					}
				}
			}
		}
		if best == nil && ing.Spec.DefaultBackend != nil {
			best, ns = ing.Spec.DefaultBackend, ing.Namespace
		}
	}
	if best == nil || best.Service == nil {
		r := nginxError(404)
		r.server, r.body = "", strings.ReplaceAll(r.body, "nginx/1.27.3", "nginx")
		return r
	}
	if o, err := c.Store.Get(gvrServices, ns, best.Service.Name); err == nil {
		svc := o.(*corev1.Service)
		for _, sp := range svc.Spec.Ports {
			if sp.Port == best.Service.Port.Number || sp.Name != "" && sp.Name == best.Service.Port.Name {
				if to, e := c.connect(t.pod, svc.Spec.ClusterIP, sp.Port, corev1.ProtocolTCP); e == netOK && !to.api {
					r := c.answer(to, t.pod, method, host, uri)
					r.server = ""
					return r
				}
			}
		}
	}
	r := nginxError(503)
	r.server, r.body = "", strings.ReplaceAll(r.body, "nginx/1.27.3", "nginx")
	return r
}

func (c *Cluster) accessLog(t *target, line string) {
	if len(t.ct.Lines) < maxLogLines {
		t.ct.Lines = append(t.ct.Lines, logLine{At: c.Clock.Now(), Text: line})
	}
}

// fetch performs an HTTP request from inside a container.
func (p *process) fetch(method, raw string, header map[string]string, body string) (*url.URL, answer, int32, httpResponse, netErr) {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return &url.URL{Host: raw}, answer{}, 0, httpResponse{}, netResolve
	}
	port := int32(80)
	if u.Scheme == "https" {
		port = 443
	}
	if n, err := strconv.Atoi(u.Port()); err == nil {
		port = int32(n)
	}
	a, e := p.resolve(u.Hostname())
	if e != netOK {
		return u, a, port, httpResponse{}, e
	}
	if len(a.ips) == 0 {
		return u, a, port, httpResponse{}, netResolve
	}
	t, e := p.c.connect(p.pod, a.ips[int(p.c.next())%len(a.ips)], port, corev1.ProtocolTCP)
	if e != netOK {
		return u, a, port, httpResponse{}, e
	}
	if p.hits != nil && strings.HasSuffix(a.name, ".svc."+clusterDomain) {
		p.hits[strings.TrimSuffix(a.name, ".svc."+clusterDomain)]++
	}
	uri := u.RequestURI()
	if t.api {
		if p.main || p.c.api == nil {
			return u, a, port, httpResponse{code: 401, typ: "application/json"}, netOK
		}
		p.c.mu.Unlock()
		code, b := p.c.api(method, uri, strings.TrimPrefix(header["authorization"], "Bearer "), body)
		p.c.mu.Lock()
		return u, a, port, httpResponse{code: code, typ: "application/json", body: string(b)}, netOK
	}
	host := u.Host
	if h := header["host"]; h != "" {
		host = h
	}
	return u, a, port, p.c.answer(t, p.pod, method, host, uri), netOK
}

// nginxConfig returns the effective server configuration.
func (p *process) nginxConfig() string {
	conf, _ := p.v.read("/etc/nginx/nginx.conf")
	s := string(conf)
	if strings.Contains(s, "conf.d") {
		for _, n := range p.v.list("/etc/nginx/conf.d") {
			if strings.HasSuffix(n, ".conf") {
				d, _ := p.v.read("/etc/nginx/conf.d/" + n)
				s += "\n" + string(d)
			}
		}
	}
	return regexp.MustCompile(`(?m)#.*$`).ReplaceAllString(s, "")
}

func (p *process) serve(kind, root string, ports ...int32) int {
	p.server, p.docRoot, p.endless = kind, root, p.main
	p.ports = append(p.ports, ports...)
	return 0
}

var serverCommands = map[string]command{
	"docker-entrypoint.sh": func(p *process, a []string, std stdio) int {
		prof := profileOf(p.spec.Image)
		if len(a) > 1 && !strings.HasPrefix(a[1], "-") {
			return p.call(a[1:], std)
		}
		if len(prof.Cmd) > 0 {
			return p.call(append(slices.Clone(prof.Cmd[:1]), a[1:]...), std)
		}
		return 0
	},
	"nginx": func(p *process, a []string, std stdio) int {
		f, _ := opts(a, "gsc")
		conf := p.nginxConfig()
		switch {
		case has(f, "v", "V"):
			_, _ = fmt.Fprintln(std.err, "nginx version: nginx/1.27.3")
			return 0
		case has(f, "t", "T"):
			_, _ = fmt.Fprintln(std.err, "nginx: the configuration file /etc/nginx/nginx.conf syntax is ok\nnginx: configuration file /etc/nginx/nginx.conf test is successful")
			return 0
		case has(f, "s"):
			return 0
		}
		if strings.Count(conf, "{") != strings.Count(conf, "}") {
			_, _ = fmt.Fprintln(std.err, "nginx: [emerg] unexpected end of file, expecting \"}\" in /etc/nginx/nginx.conf")
			return 1
		}
		root := "/usr/share/nginx/html"
		if m := regexp.MustCompile(`\broot\s+([^;]+);`).FindStringSubmatch(conf); m != nil {
			root = strings.TrimSpace(m[1])
		}
		var ports []int32
		for _, m := range regexp.MustCompile(`\blisten\s+(?:[^;\s]*:)?(\d+)`).FindAllStringSubmatch(conf, -1) {
			n, _ := strconv.Atoi(m[1])
			if !slices.Contains(ports, int32(n)) {
				ports = append(ports, int32(n))
			}
		}
		if len(ports) == 0 {
			ports = []int32{80}
		}
		if p.v.uid != 0 && slices.ContainsFunc(ports, func(n int32) bool { return n < 1024 }) && profileOf(p.spec.Image).UID == 0 {
			_, _ = fmt.Fprintf(std.err, "%s [emerg] 1#1: mkdir() \"/var/cache/nginx/client_temp\" failed (13: Permission denied)\nnginx: [emerg] mkdir() \"/var/cache/nginx/client_temp\" failed (13: Permission denied)\n", p.now().UTC().Format("2006/01/02 15:04:05"))
			return 1
		}
		for _, dir := range []string{"/var/cache/nginx", "/var/run"} {
			if e := p.v.write(dir+"/.probe", nil, false, p.now()); e == errReadFS {
				_, _ = fmt.Fprintf(std.err, "%s [emerg] 1#1: mkdir() \"/var/cache/nginx/client_temp\" failed (30: Read-only file system)\nnginx: [emerg] mkdir() \"/var/cache/nginx/client_temp\" failed (30: Read-only file system)\n", p.now().UTC().Format("2006/01/02 15:04:05"))
				return 1
			}
			_ = p.v.remove(dir+"/.probe", p.now())
		}
		p.startLogs(std)
		p.serve("nginx", root, ports...)
		if !strings.Contains(f["g"]+conf, "daemon off") {
			p.endless = false
		}
		return 0
	},
	"httpd-foreground": func(p *process, _ []string, std stdio) int {
		p.startLogs(std)
		return p.serve("httpd", "/usr/local/apache2/htdocs", 80)
	},
	"httpd": func(p *process, a []string, std stdio) int {
		f, _ := opts(a, "phu")
		if !profileOf(p.spec.Image).Busybox {
			return serverCommands2["httpd-foreground"](p, a, std)
		}
		port := 80
		if v := f["p"]; v != "" {
			port, _ = strconv.Atoi(v[strings.LastIndex(v, ":")+1:])
		}
		root := p.cwd
		if v := f["h"]; v != "" {
			root = p.abs(v)
		}
		p.serve("busybox-httpd", root, int32(port))
		if !has(f, "f") {
			p.endless = false
		}
		return 0
	},
	"http-echo": func(p *process, a []string, std stdio) int {
		port, text := 5678, p.env["ECHO_TEXT"]
		for i, x := range a[1:] {
			k, v, ok := strings.Cut(strings.TrimLeft(x, "-"), "=")
			if !ok && i+2 < len(a) {
				v = a[i+2]
			}
			switch k {
			case "text":
				text = v
			case "listen":
				port, _ = strconv.Atoi(v[strings.LastIndex(v, ":")+1:])
			}
		}
		if text == "" {
			_, _ = fmt.Fprintln(std.err, "Missing -text option!")
			return 127
		}
		_, _ = fmt.Fprintf(std.err, "%s [INFO] server is listening on :%d\n", p.now().UTC().Format("2006/01/02 15:04:05"), port)
		p.env["ECHO_TEXT"] = text
		return p.serve("http-echo", "", int32(port))
	},
	"agnhost": func(p *process, a []string, std stdio) int {
		sub := "pause"
		if len(a) > 1 {
			sub = a[1]
		}
		port := map[string]int{"serve-hostname": 9376, "netexec": 8080, "liveness": 8080}[sub]
		for i, x := range a {
			if k, v, ok := strings.Cut(x, "="); ok && (k == "--port" || k == "--http-port") {
				port, _ = strconv.Atoi(v)
			} else if (x == "--port" || x == "--http-port") && i+1 < len(a) {
				port, _ = strconv.Atoi(a[i+1])
			}
		}
		if port == 0 {
			return p.serve("pause", "")
		}
		_, _ = fmt.Fprintf(std.err, "%s Started HTTP server on port %d\n", p.now().UTC().Format("2006/01/02 15:04:05"), port)
		return p.serve("agnhost", "", int32(port))
	},
	"pause": func(p *process, _ []string, _ stdio) int { return p.serve("pause", "") },
	"python3": func(p *process, a []string, std stdio) int {
		return serverCommands2["python"](p, a, std)
	},
	"python": func(p *process, a []string, std stdio) int {
		if i := slices.Index(a, "http.server"); i > 0 {
			port := 8000
			if i+1 < len(a) {
				if n, err := strconv.Atoi(a[i+1]); err == nil {
					port = n
				}
			}
			return p.serve("python", p.cwd, int32(port))
		}
		if len(a) > 1 && (a[1] == "-V" || a[1] == "--version") {
			_, _ = fmt.Fprintln(std.out, "Python 3.12.8")
			return 0
		}
		return fail(std, "python: only \"python -m http.server\" is supported by the simulated container")
	},
}

// serverCommands2 breaks the initialisation cycle of aliases.
var serverCommands2 map[string]command

func init() { serverCommands2 = serverCommands }

func (p *process) startLogs(std stdio) {
	prof := profileOf(p.spec.Image)
	if prof.Logs == nil || !p.main {
		return
	}
	for _, l := range prof.Logs(p.spec, p.now()) {
		_, _ = fmt.Fprintln(std.out, l)
	}
}

// ---------------------------------------------------------------------------
// Client commands

var netCommands = map[string]command{
	"nslookup": func(p *process, a []string, std stdio) int {
		var names []string
		for _, x := range a[1:] {
			if !strings.HasPrefix(x, "-") {
				names = append(names, x)
			}
		}
		if len(names) == 0 {
			return fail(std, "nslookup: missing name")
		}
		name := names[0]
		old := regexp.MustCompile(`^1\.(2[0-8]|1\d)(\.|$)`).MatchString(ParseImage(p.spec.Image).Tag)
		if ip := net.ParseIP(name); ip != nil {
			if e := p.dnsReachable(); e != netOK {
				return fail(std, ";; connection timed out; no servers could be reached")
			}
			host := p.c.reverse(name)
			if host == "" {
				return fail(std, "** server can't find %s: NXDOMAIN", name)
			}
			_, _ = fmt.Fprintf(std.out, "Server:\t\t10.96.0.10\nAddress:\t10.96.0.10:53\n\n%s\tname = %s\n\n", name, host)
			return 0
		}
		ans, e := p.resolve(name)
		if e == netDNS {
			return fail(std, ";; connection timed out; no servers could be reached\n")
		}
		if old {
			_, _ = fmt.Fprintf(std.out, "Server:    10.96.0.10\nAddress 1: 10.96.0.10 kube-dns.kube-system.svc.cluster.local\n\n")
			if e != netOK {
				return fail(std, "nslookup: can't resolve '%s'", name)
			}
			_, _ = fmt.Fprintf(std.out, "Name:      %s\n", name)
			for i, ip := range ans.ips {
				_, _ = fmt.Fprintf(std.out, "Address %d: %s %s\n", i+1, ip, p.c.reverse(ip))
			}
			return 0
		}
		_, _ = fmt.Fprint(std.out, "Server:\t\t10.96.0.10\nAddress:\t10.96.0.10:53\n\n")
		if e != netOK {
			_, _ = fmt.Fprintf(std.out, "** server can't find %s: NXDOMAIN\n\n", name)
			return 1
		}
		if ans.cname != "" {
			_, _ = fmt.Fprintf(std.out, "%s\tcanonical name = %s\n\n", ans.name, ans.cname)
		}
		for _, ip := range ans.ips {
			_, _ = fmt.Fprintf(std.out, "Name:\t%s\nAddress: %s\n", ans.name, ip)
		}
		_, _ = fmt.Fprintln(std.out)
		return 0
	},
	"dig": func(p *process, a []string, std stdio) int {
		name, short, search := "", false, false
		for _, x := range a[1:] {
			switch {
			case x == "+short":
				short = true
			case x == "+search":
				search = true
			case strings.HasPrefix(x, "+"), strings.HasPrefix(x, "@"), strings.HasPrefix(x, "-"), x == "A", x == "IN":
			default:
				name = x
			}
		}
		q := name
		if !search {
			q = strings.TrimSuffix(name, ".") + "."
		}
		ans, e := p.resolve(q)
		if e == netDNS {
			_ = fail(std, ";; connection timed out; no servers could be reached")
			return 9
		}
		if short {
			for _, ip := range ans.ips {
				_, _ = fmt.Fprintln(std.out, ip)
			}
			return 0
		}
		status := "NOERROR"
		if e != netOK {
			status = "NXDOMAIN"
		}
		_, _ = fmt.Fprintf(std.out, "\n; <<>> DiG 9.18 <<>> %s\n;; ->>HEADER<<- opcode: QUERY, status: %s, id: 1\n\n;; QUESTION SECTION:\n;%s.\t\tIN\tA\n", strings.Join(a[1:], " "), status, strings.TrimSuffix(name, "."))
		if len(ans.ips) > 0 {
			_, _ = fmt.Fprintln(std.out, "\n;; ANSWER SECTION:")
			for _, ip := range ans.ips {
				_, _ = fmt.Fprintf(std.out, "%s.\t30\tIN\tA\t%s\n", ans.name, ip)
			}
		}
		_, _ = fmt.Fprintln(std.out, "\n;; SERVER: 10.96.0.10#53(10.96.0.10) (UDP)")
		return 0
	},
	"getent": func(p *process, a []string, std stdio) int {
		if len(a) < 3 {
			return 1
		}
		ans, e := p.resolve(a[2])
		if e != netOK || len(ans.ips) == 0 {
			return 2
		}
		_, _ = fmt.Fprintf(std.out, "%-16s  %s  %s\n", ans.ips[0], ans.name, a[2])
		return 0
	},
	"wget": cmdWget,
	"curl": cmdCurl,
	"nc":   cmdNc,
	"telnet": func(p *process, a []string, std stdio) int {
		return cmdNc(p, append([]string{"nc", "-zv"}, a[1:]...), std)
	},
	"ping": func(p *process, a []string, std stdio) int {
		f, rest := opts(a, "cWwi")
		if len(rest) == 0 {
			return fail(std, "ping: missing host")
		}
		ans, e := p.resolve(rest[0])
		if e != netOK || len(ans.ips) == 0 {
			return fail(std, "ping: bad address '%s'", rest[0])
		}
		n := 4
		if v, err := strconv.Atoi(f["c"]); err == nil {
			n = min(v, 20)
		}
		ip := ans.ips[0]
		_, _ = fmt.Fprintf(std.out, "PING %s (%s): 56 data bytes\n", rest[0], ip)
		up := p.c.podByIP(ip) != nil || strings.HasPrefix(ip, "127.")
		for _, x := range listTyped[*corev1.Node](p.c, gvrNodes, "") {
			up = up || nodeIP(x) == ip
		}
		got := 0
		for i := 0; i < n && up; i++ {
			got++
			_, _ = fmt.Fprintf(std.out, "64 bytes from %s: seq=%d ttl=62 time=0.%03d ms\n", ip, i, 80+hash64(ip, strconv.Itoa(i))%90)
		}
		p.off += time.Duration(n) * time.Second
		_, _ = fmt.Fprintf(std.out, "\n--- %s ping statistics ---\n%d packets transmitted, %d packets received, %d%% packet loss\n", rest[0], n, got, 100-100*got/max(n, 1))
		return b2i(got == 0)
	},
	"ip": func(p *process, a []string, std stdio) int {
		_, _ = fmt.Fprintf(std.out, "1: lo: <LOOPBACK,UP,LOWER_UP> mtu 65536 qdisc noqueue state UNKNOWN qlen 1000\n    inet 127.0.0.1/8 scope host lo\n2: eth0@if7: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 qdisc noqueue state UP\n    inet %s/24 scope global eth0\n", p.rt.IP)
		return 0
	},
	"ifconfig": func(p *process, _ []string, std stdio) int {
		_, _ = fmt.Fprintf(std.out, "eth0      Link encap:Ethernet\n          inet addr:%s  Mask:255.255.255.0\n\nlo        Link encap:Local Loopback\n          inet addr:127.0.0.1  Mask:255.0.0.0\n", p.rt.IP)
		return 0
	},
	"netstat": cmdListeners, "ss": cmdListeners,
}

func cmdListeners(p *process, _ []string, std stdio) int {
	_, _ = fmt.Fprintln(std.out, "Active Internet connections (only servers)\nProto Recv-Q Send-Q Local Address           Foreign Address         State")
	for _, ct := range p.rt.Containers {
		if ct.Phase != cRunning {
			continue
		}
		for _, port := range ct.Plan.Ports {
			_, _ = fmt.Fprintf(std.out, "tcp        0      0 %-23s 0.0.0.0:*               LISTEN\n", fmt.Sprintf("0.0.0.0:%d", port))
		}
	}
	return 0
}

// reverse returns the DNS name of a cluster IP.
func (c *Cluster) reverse(ip string) string {
	for _, svc := range listTyped[*corev1.Service](c, gvrServices, "") {
		if svc.Spec.ClusterIP == ip {
			return svc.Name + "." + svc.Namespace + ".svc." + clusterDomain
		}
	}
	if p := c.podByIP(ip); p != nil {
		for _, svc := range listTyped[*corev1.Service](c, gvrServices, p.Namespace) {
			if len(svc.Spec.Selector) > 0 && selects(&metav1.LabelSelector{MatchLabels: svc.Spec.Selector}, p.Labels) {
				return strings.ReplaceAll(ip, ".", "-") + "." + svc.Name + "." + p.Namespace + ".svc." + clusterDomain
			}
		}
	}
	return ""
}

func cmdWget(p *process, a []string, std stdio) int {
	out, spider, quiet, raw := "", false, false, ""
	header := map[string]string{}
	for i := 1; i < len(a); i++ {
		x := a[i]
		val := func(short string) string {
			if len(x) > len(short) {
				return x[len(short):]
			}
			if i+1 < len(a) {
				i++
				return a[i]
			}
			return ""
		}
		switch {
		case x == "--spider":
			spider = true
		case strings.HasPrefix(x, "--header"):
			h := strings.TrimPrefix(val("--header"), "=")
			k, v, _ := strings.Cut(h, ":")
			header[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		case strings.HasPrefix(x, "--timeout"), strings.HasPrefix(x, "--tries"):
			_ = val(strings.SplitN(x, "=", 2)[0])
		case strings.HasPrefix(x, "--"):
		case strings.HasPrefix(x, "-T"), strings.HasPrefix(x, "-t"):
			_ = val(x[:2])
		case strings.HasPrefix(x, "-") && len(x) > 1:
			if j := strings.IndexByte(x, 'O'); j > 0 {
				quiet = quiet || strings.Contains(x[:j], "q")
				out = val(x[:j+1])
			} else {
				quiet = quiet || strings.Contains(x, "q")
			}
		default:
			raw = x
		}
	}
	if raw == "" {
		return fail(std, "wget: missing URL")
	}
	u, ans, port, r, e := p.fetch("GET", raw, header, "")
	switch e {
	case netResolve, netDNS:
		return fail(std, "wget: bad address '%s'", u.Host)
	}
	ip := ""
	if len(ans.ips) > 0 {
		ip = ans.ips[0]
	}
	if !quiet {
		_, _ = fmt.Fprintf(std.err, "Connecting to %s (%s:%d)\n", u.Host, ip, port)
	}
	switch {
	case e == netRefused:
		return fail(std, "wget: can't connect to remote host (%s): Connection refused", ip)
	case e == netTimeout:
		return fail(std, "wget: download timed out")
	case r.code == 0:
		return fail(std, "wget: error getting response: Connection reset by peer")
	case r.code >= 400:
		return fail(std, "wget: server returned error: HTTP/1.1 %d %s", r.code, httpStatus[r.code])
	}
	if spider {
		if !quiet {
			_, _ = fmt.Fprintln(std.err, "remote file exists")
		}
		return 0
	}
	if out == "-" {
		if !quiet {
			_, _ = fmt.Fprintln(std.err, "writing to stdout")
		}
		_, _ = io.WriteString(std.out, r.body)
		return 0
	}
	if out == "" {
		if out = path.Base(u.Path); out == "." || out == "/" || out == "" {
			out = "index.html"
		}
	}
	if !quiet {
		_, _ = fmt.Fprintf(std.err, "saving to '%s'\n'%s' saved\n", out, out)
	}
	if w := p.v.write(p.abs(out), []byte(r.body), false, p.now()); w != "" {
		return fail(std, "wget: can't open '%s': %s", out, w)
	}
	return 0
}

func cmdCurl(p *process, a []string, std stdio) int {
	method, out, format, raw, body := "", "", "", "", ""
	head, include, silent, failing, verbose, showErr, follow := false, false, false, false, false, false, false
	header := map[string]string{}
	maxTime := ""
	for i := 1; i < len(a); i++ {
		x := a[i]
		next := func() string {
			if i+1 < len(a) {
				i++
				return a[i]
			}
			return ""
		}
		setHeader := func(h string) {
			k, v, _ := strings.Cut(h, ":")
			header[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
		if strings.HasPrefix(x, "--") {
			name, v, ok := strings.Cut(x[2:], "=")
			arg := func() string {
				if ok {
					return v
				}
				return next()
			}
			switch name {
			case "request":
				method = arg()
			case "output":
				out = arg()
			case "write-out":
				format = arg()
			case "header":
				setHeader(arg())
			case "data", "data-raw", "data-binary", "json":
				body = arg()
			case "max-time", "connect-timeout":
				maxTime = arg()
			case "resolve", "user", "cacert", "cert", "key", "retry", "retry-delay", "user-agent":
				_ = arg()
			case "head":
				head = true
			case "include":
				include = true
			case "silent":
				silent = true
			case "show-error":
				showErr = true
			case "fail":
				failing = true
			case "verbose":
				verbose = true
			case "location":
				follow = true
			case "version":
				_, _ = fmt.Fprintln(std.out, "curl 8.11.1 (simulated)")
				return 0
			}
			continue
		}
		if !strings.HasPrefix(x, "-") || x == "-" {
			raw = x
			continue
		}
		for j := 1; j < len(x); j++ {
			arg := func() string {
				if j+1 < len(x) {
					v := x[j+1:]
					j = len(x)
					return v
				}
				return next()
			}
			switch x[j] {
			case 'X':
				method = arg()
			case 'o':
				out = arg()
			case 'w':
				format = arg()
			case 'H':
				setHeader(arg())
			case 'd':
				body = arg()
			case 'm':
				maxTime = arg()
			case 'u', 'A', 'E', 'b', 'c', 'e':
				_ = arg()
			case 'I':
				head = true
			case 'i':
				include = true
			case 's':
				silent = true
			case 'S':
				showErr = true
			case 'f':
				failing = true
			case 'v':
				verbose = true
			case 'L':
				follow = true
			}
		}
	}
	_ = follow
	if raw == "" {
		_ = fail(std, "curl: try 'curl --help' or 'curl --manual' for more information")
		return 2
	}
	if method == "" {
		method = "GET"
		if body != "" {
			method = "POST"
		}
		if head {
			method = "HEAD"
		}
	}
	if verbose {
		silent = true
		showErr = true
	}
	u, ans, port, r, e := p.fetch(method, raw, header, body)
	report := func(code int, msg string) int {
		if format != "" {
			_, _ = io.WriteString(std.out, unescape(strings.NewReplacer("%{http_code}", "000", "%{response_code}", "000").Replace(format)))
		}
		if !silent || showErr {
			_, _ = fmt.Fprintf(std.err, "curl: (%d) %s\n", code, msg)
		}
		return code
	}
	switch e {
	case netResolve:
		return report(6, "Could not resolve host: "+u.Hostname())
	case netDNS:
		return report(28, "Resolving timed out after 5000 milliseconds")
	case netRefused:
		return report(7, fmt.Sprintf("Failed to connect to %s port %d after 1 ms: Couldn't connect to server", u.Hostname(), port))
	case netTimeout:
		if maxTime != "" {
			d, _ := strconv.ParseFloat(maxTime, 64)
			return report(28, fmt.Sprintf("Connection timed out after %d milliseconds", int(d*1000)+1))
		}
		return report(28, fmt.Sprintf("Failed to connect to %s port %d after 129952 ms: Couldn't connect to server", u.Hostname(), port))
	}
	if r.code == 0 {
		return report(52, "Empty reply from server")
	}
	var hb strings.Builder
	_, _ = fmt.Fprintf(&hb, "HTTP/1.1 %d %s\r\n", r.code, httpStatus[r.code])
	if r.server != "" {
		_, _ = fmt.Fprintf(&hb, "Server: %s\r\n", r.server)
	}
	_, _ = fmt.Fprintf(&hb, "Date: %s\r\nContent-Type: %s\r\nContent-Length: %d\r\nConnection: keep-alive\r\n\r\n", p.now().UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT"), r.typ, len(r.body))
	if verbose {
		ip := ""
		if len(ans.ips) > 0 {
			ip = ans.ips[0]
		}
		_, _ = fmt.Fprintf(std.err, "*   Trying %s:%d...\n* Connected to %s (%s) port %d\n> %s %s HTTP/1.1\n> Host: %s\n> User-Agent: curl/8.11.1\n> Accept: */*\n>\n", ip, port, u.Hostname(), ip, port, method, u.RequestURI(), u.Host)
		for _, l := range strings.Split(strings.TrimSpace(hb.String()), "\r\n") {
			_, _ = fmt.Fprintln(std.err, "< "+l)
		}
		_, _ = fmt.Fprintln(std.err, "<")
	}
	if failing && r.code >= 400 {
		_ = report(22, fmt.Sprintf("The requested URL returned error: %d", r.code))
		return 22
	}
	text := r.body
	if head {
		text = hb.String()
	} else if include {
		text = hb.String() + text
	}
	switch out {
	case "", "-":
		_, _ = io.WriteString(std.out, text)
	case "/dev/null":
	default:
		if w := p.v.write(p.abs(out), []byte(text), false, p.now()); w != "" {
			return report(23, "Failed writing received data to disk/application")
		}
	}
	if format != "" {
		code := strconv.Itoa(r.code)
		_, _ = io.WriteString(std.out, unescape(strings.NewReplacer("%{http_code}", code, "%{response_code}", code, "%{size_download}", strconv.Itoa(len(r.body)), "%{time_total}", "0.002113").Replace(format)))
	}
	return 0
}

func cmdNc(p *process, a []string, std stdio) int {
	f, rest := opts(a, "wpesX")
	if has(f, "l") {
		port, _ := strconv.Atoi(f["p"])
		if port == 0 && len(rest) > 0 {
			port, _ = strconv.Atoi(rest[len(rest)-1])
		}
		return p.serve("nc", "", int32(port))
	}
	if len(rest) < 2 {
		return fail(std, "nc: missing host or port")
	}
	port, err := strconv.Atoi(rest[1])
	if err != nil {
		return fail(std, "nc: bad port '%s'", rest[1])
	}
	ans, e := p.resolve(rest[0])
	if e != netOK || len(ans.ips) == 0 {
		return fail(std, "nc: bad address '%s'", rest[0])
	}
	proto := corev1.ProtocolTCP
	if has(f, "u") {
		proto = corev1.ProtocolUDP
	}
	_, e = p.c.connect(p.pod, ans.ips[0], int32(port), proto)
	switch e {
	case netRefused:
		return fail(std, "nc: %s (%s:%d): Connection refused", rest[0], ans.ips[0], port)
	case netTimeout:
		return fail(std, "nc: %s (%s:%d): Connection timed out", rest[0], ans.ips[0], port)
	}
	if has(f, "v") {
		_, _ = fmt.Fprintf(std.err, "%s (%s:%d) open\n", rest[0], ans.ips[0], port)
	}
	return 0
}

// cmdTar creates and extracts uncompressed archives on stdin/stdout, which is
// what "kubectl cp" needs.
func cmdTar(p *process, a []string, std stdio) int {
	mode, dir, file := "", p.cwd, ""
	var names []string
	for i := 1; i < len(a); i++ {
		x := a[i]
		if x == "-C" && i+1 < len(a) {
			i++
			dir = p.abs(a[i])
			continue
		}
		if i == 1 || strings.HasPrefix(x, "-") && len(x) > 1 {
			for _, r := range strings.TrimPrefix(x, "-") {
				if r == 'c' || r == 'x' || r == 't' {
					mode = string(r)
				}
				if r == 'f' && i+1 < len(a) {
					i++
					file = a[i]
				}
			}
			continue
		}
		names = append(names, x)
	}
	if mode == "c" {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		code := 0
		var add func(name, full string)
		add = func(name, full string) {
			st := p.v.stat(full)
			if st == nil {
				code = fail(std, "tar: %s: Cannot stat: %s", name, errNoEnt)
				return
			}
			h := &tar.Header{Name: strings.TrimPrefix(name, "/"), Mode: int64(st.Mode), ModTime: p.v.now, Typeflag: tar.TypeReg}
			if st.Dir {
				h.Typeflag, h.Name = tar.TypeDir, strings.TrimSuffix(h.Name, "/")+"/"
				_ = w.WriteHeader(h)
				for _, n := range p.v.list(full) {
					add(strings.TrimSuffix(name, "/")+"/"+n, path.Join(full, n))
				}
				return
			}
			d := st.Data
			h.Size = int64(len(d))
			_ = w.WriteHeader(h)
			_, _ = w.Write(d)
		}
		for _, n := range names {
			full := n
			if !strings.HasPrefix(n, "/") {
				full = path.Join(dir, n)
			}
			add(n, full)
		}
		_ = w.Close()
		if file == "" || file == "-" {
			_, _ = std.out.Write(buf.Bytes())
		} else if e := p.v.write(p.abs(file), buf.Bytes(), false, p.now()); e != "" {
			return fail(std, "tar: %s: %s", file, e)
		}
		return code * 2
	}
	var in io.Reader = std.in
	if file != "" && file != "-" {
		d, e := p.v.read(p.abs(file))
		if e != "" {
			return fail(std, "tar: %s: Cannot open: %s", file, e)
		}
		in = bytes.NewReader(d)
	}
	r := tar.NewReader(in)
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			return 0
		}
		if err != nil {
			return fail(std, "tar: invalid tar header checksum")
		}
		if mode == "t" {
			_, _ = fmt.Fprintln(std.out, h.Name)
			continue
		}
		full := path.Join(dir, h.Name)
		if h.Typeflag == tar.TypeDir {
			if e := p.v.mkdir(full, p.now()); e != "" && e != errExists {
				return fail(std, "tar: %s: Cannot mkdir: %s", h.Name, e)
			}
			continue
		}
		d, _ := io.ReadAll(r)
		if e := p.v.write(full, d, false, p.now()); e != "" {
			_, _ = fmt.Fprintf(std.err, "tar: %s: Cannot open: %s\ntar: Exiting with failure status due to previous errors\n", h.Name, e)
			return 2
		}
	}
}
