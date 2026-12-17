package sim

import (
	"bufio"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// ImageProfile describes how a simulated image behaves. No image is ever
// downloaded or executed; the profile drives the simulated container.
type ImageProfile struct {
	// Repo is the normalised repository path, e.g. "docker.io/library/nginx".
	Repo string
	// Tags lists valid tags as a regular expression.
	Tags *regexp.Regexp
	// SizeMB is shown in "Pulled" events.
	SizeMB int
	// Ports the simulated process listens on.
	Ports []int32
	// HealthPaths that answer HTTP 200; empty means every path answers 200.
	HealthPaths []string
	// RequiredEnv variables; if one is missing the process exits with code 1.
	RequiredEnv []string
	// MemoryMB is the simulated working set; a lower memory limit causes OOMKilled.
	MemoryMB int64
	// Shell images interpret command/args (sleep, exit N, ...).
	Shell bool
	// Logs returns synthetic startup log lines.
	Logs func(c *corev1.Container, t time.Time) []string
	// Entry and Cmd are ENTRYPOINT and CMD of the image.
	Entry, Cmd []string
	// Main is the command line shown by ps; Server the kind of server the
	// default process is.
	Main, Server string
	// NoShell images contain nothing but their program.
	NoShell bool
	// Busybox images have the busybox applets.
	Busybox bool
	// Tools are further programs in the image.
	Tools []string
	UID   int64
	Dir   string
	Env   map[string]string
	Files map[string]string
	// Simulated images exist only inside the simulator (kubedrill/*); they are
	// never looked up in a real registry.
	Simulated bool
}

var semverish = `(\d+)(\.\d+){0,2}`

const (
	welcomeNginx = "<!DOCTYPE html>\n<html>\n<head>\n<title>Welcome to nginx!</title>\n<style>\nhtml { color-scheme: light dark; }\nbody { width: 35em; margin: 0 auto;\nfont-family: Tahoma, Verdana, Arial, sans-serif; }\n</style>\n</head>\n<body>\n<h1>Welcome to nginx!</h1>\n<p>If you see this page, the nginx web server is successfully installed and\nworking. Further configuration is required.</p>\n\n<p>For online documentation and support please refer to\n<a href=\"http://nginx.org/\">nginx.org</a>.<br/>\nCommercial support is available at\n<a href=\"http://nginx.com/\">nginx.com</a>.</p>\n\n<p><em>Thank you for using nginx.</em></p>\n</body>\n</html>\n"
	nginxConf    = "\nuser  nginx;\nworker_processes  auto;\n\nerror_log  /var/log/nginx/error.log notice;\npid        /run/nginx.pid;\n\n\nevents {\n    worker_connections  1024;\n}\n\n\nhttp {\n    include       /etc/nginx/mime.types;\n    default_type  application/octet-stream;\n\n    sendfile        on;\n    keepalive_timeout  65;\n\n    include /etc/nginx/conf.d/*.conf;\n}\n"
	nginxSite    = "server {\n    listen       80;\n    server_name  localhost;\n\n    location / {\n        root   /usr/share/nginx/html;\n        index  index.html index.htm;\n    }\n\n    error_page   500 502 503 504  /50x.html;\n}\n"
	page50x      = "<!DOCTYPE html>\n<html>\n<head>\n<title>Error</title>\n</head>\n<body>\n<h1>An error occurred.</h1>\n</body>\n</html>\n"
)

func nginxFiles(port string) map[string]string {
	return map[string]string{"/usr/share/nginx/html/index.html": welcomeNginx, "/usr/share/nginx/html/50x.html": page50x, "/etc/nginx/nginx.conf": nginxConf, "/etc/nginx/mime.types": "types { }\n",
		"/etc/nginx/conf.d/default.conf": strings.Replace(nginxSite, "listen       80;", "listen       "+port+";", 1), "/var/cache/nginx/": "", "/var/log/nginx/": "", "/docker-entrypoint.d/": ""}
}

var (
	nginxCmd = []string{"nginx", "-g", "daemon off;"}
	entry    = []string{"docker-entrypoint.sh"}
	netTools = strings.Fields("curl wget nslookup dig getent nc ping ps ip ifconfig netstat ss telnet free kill")
	anyTag   = regexp.MustCompile(`.`)
)

// shellImage is an image whose default command is a shell.
func shellImage(repo, tags string, size int, mem int64, busybox bool, tools ...string) *ImageProfile {
	cmd := "sh"
	if !busybox {
		cmd = "bash"
	}
	return &ImageProfile{Repo: repo, Tags: regexp.MustCompile(tags), SizeMB: size, MemoryMB: mem, Shell: true, Cmd: []string{cmd}, Main: cmd, Busybox: busybox, Tools: tools}
}

var catalog = []*ImageProfile{
	{Repo: "docker.io/library/nginx", Tags: regexp.MustCompile(`^(latest|stable|mainline|alpine|stable-alpine|mainline-alpine|perl|1\.(1[0-9]|2[0-9])(\.\d{1,2})?(-alpine|-perl|-bookworm|-alpine-slim)?)$`),
		SizeMB: 72, Ports: []int32{80}, MemoryMB: 12, Logs: nginxLogs, Entry: entry, Cmd: nginxCmd, Main: "nginx: master process nginx -g daemon off;", Server: "nginx",
		Tools: []string{"nginx", "curl", "getent", "docker-entrypoint.sh"}, Files: nginxFiles("80"), Env: map[string]string{"NGINX_VERSION": "1.27.3"}},
	{Repo: "docker.io/nginxinc/nginx-unprivileged", Tags: anyTag, SizeMB: 72, Ports: []int32{8080}, MemoryMB: 12, Logs: nginxLogs, Entry: entry, Cmd: nginxCmd, Main: "nginx: master process nginx -g daemon off;", Server: "nginx",
		Tools: []string{"nginx", "curl", "getent", "docker-entrypoint.sh"}, Files: nginxFiles("8080"), UID: 101},
	{Repo: "docker.io/library/httpd", Tags: regexp.MustCompile(`^(latest|alpine|2(\.4(\.\d{1,2})?)?(-alpine)?)$`), SizeMB: 58, Ports: []int32{80}, MemoryMB: 20, Logs: genericServerLogs("httpd", 80),
		Cmd: []string{"httpd-foreground"}, Main: "httpd -DFOREGROUND", Server: "httpd", Tools: []string{"httpd-foreground", "httpd", "getent"}, Dir: "/usr/local/apache2", Files: map[string]string{"/usr/local/apache2/htdocs/index.html": "<html><body><h1>It works!</h1></body></html>\n"}},
	{Repo: "docker.io/library/redis", Tags: regexp.MustCompile(`^(latest|alpine|` + semverish + `(-alpine|-bookworm)?)$`), SizeMB: 45, Ports: []int32{6379}, MemoryMB: 8, Logs: redisLogs,
		Entry: entry, Cmd: []string{"redis-server"}, Main: "redis-server *:6379", Server: "redis", Tools: []string{"redis-cli"}, Dir: "/data", Files: map[string]string{"/data/": ""}},
	{Repo: "docker.io/library/postgres", Tags: regexp.MustCompile(`^(latest|alpine|` + semverish + `(-alpine|-bookworm)?)$`), SizeMB: 160, Ports: []int32{5432}, MemoryMB: 64, RequiredEnv: []string{"POSTGRES_PASSWORD"}, Logs: postgresLogs,
		Entry: entry, Cmd: []string{"postgres"}, Main: "postgres", Server: "postgres", Files: map[string]string{"/var/lib/postgresql/data/": ""}},
	{Repo: "docker.io/library/mysql", Tags: regexp.MustCompile(`^(latest|lts|` + semverish + `(-oracle|-debian)?)$`), SizeMB: 170, Ports: []int32{3306}, MemoryMB: 360, RequiredEnv: []string{"MYSQL_ROOT_PASSWORD"}, Logs: genericServerLogs("mysqld", 3306),
		Entry: entry, Cmd: []string{"mysqld"}, Main: "mysqld", Server: "mysql", Files: map[string]string{"/var/lib/mysql/": ""}},
	shellImage("docker.io/library/busybox", `^(latest|stable|musl|glibc|uclibc|1\.\d{2}(\.\d+)?(-musl|-glibc|-uclibc)?)$`, 2, 1, true),
	shellImage("docker.io/library/alpine", `^(latest|edge|3(\.\d{1,2}){0,2})$`, 4, 1, true),
	shellImage("docker.io/library/ubuntu", `^(latest|rolling|devel|jammy|noble|2[0-9]\.(04|10))$`, 29, 2, false, "ps", "getent", "kill", "free", "perl"),
	shellImage("docker.io/library/debian", `^(latest|stable|bookworm|trixie|bookworm-slim|trixie-slim|1[0-9](\.\d+)?)$`, 49, 2, false, "getent", "perl"),
	shellImage("docker.io/library/bash", `^(latest|5(\.\d+)*)$`, 6, 2, true),
	shellImage("docker.io/library/perl", `^(latest|slim|5(\.\d+)*(-slim|-bookworm)?)$`, 330, 4, false, "perl", "getent"),
	shellImage("docker.io/library/python", `^(latest|alpine|slim|3(\.\d{1,2}){0,2}(-alpine|-slim|-bookworm)?)$`, 380, 20, false, "python", "python3", "getent"),
	shellImage("docker.io/nicolaka/netshoot", `.`, 190, 8, false, netTools...),
	shellImage("registry.k8s.io/e2e-test-images/jessie-dnsutils", `.`, 110, 4, false, netTools...),
	shellImage("docker.io/polinux/stress", `.`, 4, 1, true, "stress"),
	{Repo: "docker.io/curlimages/curl", Tags: anyTag, SizeMB: 9, MemoryMB: 4, Shell: true, Entry: []string{"curl"}, Cmd: []string{"--help"}, Busybox: true, Tools: []string{"curl"}, UID: 100},
	{Repo: "registry.k8s.io/pause", Tags: anyTag, SizeMB: 1, MemoryMB: 1, Entry: []string{"pause"}, Main: "/pause", Server: "pause", NoShell: true, UID: 65535},
	{Repo: "registry.k8s.io/e2e-test-images/agnhost", Tags: anyTag, SizeMB: 52, MemoryMB: 10, Entry: []string{"agnhost"}, Cmd: []string{"pause"}, Main: "/agnhost", Tools: append([]string{"agnhost"}, netTools...)},
	{Repo: "docker.io/hashicorp/http-echo", Tags: anyTag, SizeMB: 4, MemoryMB: 4, Entry: []string{"http-echo"}, Main: "/http-echo", NoShell: true, UID: 65532},
	{Repo: "docker.io/traefik/whoami", Tags: anyTag, SizeMB: 3, MemoryMB: 4, Ports: []int32{80}, Main: "/whoami", Server: "whoami", NoShell: true},
	{Repo: "registry.k8s.io/hpa-example", Tags: anyTag, SizeMB: 180, MemoryMB: 12, Ports: []int32{80}, Main: "apache2 -DFOREGROUND", Server: "httpd", Files: map[string]string{"/usr/local/apache2/htdocs/index.html": "OK!"}, Tools: []string{"curl"}},
	{Repo: "docker.io/kubedrill/demo-api", Tags: regexp.MustCompile(`^(latest|1\.[0-9](\.[0-9])?)$`), SizeMB: 18, Ports: []int32{8080}, HealthPaths: []string{"/healthz", "/ready", "/"}, MemoryMB: 48, RequiredEnv: []string{"DATABASE_URL"}, Logs: demoAPILogs, Simulated: true, Main: "/demo-api", Busybox: true},
	{Repo: "docker.io/kubedrill/memory-hog", Tags: regexp.MustCompile(`^(latest|1\.0)$`), SizeMB: 6, Ports: []int32{8080}, MemoryMB: 700, Logs: genericServerLogs("memory-hog", 8080), Simulated: true, Main: "/memory-hog", Busybox: true},
	{Repo: "registry.k8s.io/coredns/coredns", Tags: regexp.MustCompile(`^v1\.\d{1,2}\.\d{1,2}$`), SizeMB: 20, Ports: []int32{53, 8080, 8181, 9153}, MemoryMB: 15, Logs: genericServerLogs("coredns", 53), Entry: []string{"/coredns"}, Main: "/coredns", NoShell: true},
	{Repo: "registry.k8s.io/ingress-nginx/controller", Tags: anyTag, SizeMB: 110, Ports: []int32{80, 443}, MemoryMB: 90, Server: "ingress-nginx", Main: "/nginx-ingress-controller", Tools: []string{"curl"}},
	controlPlane("etcd", 20, 2379, 2380), controlPlane("kube-apiserver", 27, 6443), controlPlane("kube-controller-manager", 23, 10257),
	controlPlane("kube-scheduler", 18, 10259), controlPlane("kube-proxy", 28, 10249, 10256),
}

func controlPlane(name string, size int, ports ...int32) *ImageProfile {
	return &ImageProfile{Repo: "registry.k8s.io/" + name, Tags: anyTag, SizeMB: size, Ports: ports, MemoryMB: 40, Logs: genericServerLogs(name, ports[0]), Main: name, NoShell: true}
}

// defaultProfile is used for images not in the catalog (assumed to exist,
// e.g. private registry images used in custom scenarios).
var defaultProfile = &ImageProfile{SizeMB: 25, Ports: []int32{80, 8080}, MemoryMB: 16}

// ImageRef is a parsed image reference.
type ImageRef struct {
	Registry, Path, Tag, Digest string
}

// Full returns the fully qualified reference as containerd prints it.
func (r ImageRef) Full() string {
	s := r.Registry + "/" + r.Path
	if r.Digest != "" {
		return s + "@" + r.Digest
	}
	return s + ":" + r.Tag
}

// Repo returns registry/path.
func (r ImageRef) Repo() string { return r.Registry + "/" + r.Path }

// ParseImage normalises an image reference the way the container runtime does.
func ParseImage(image string) ImageRef {
	ref := ImageRef{}
	name := image
	if i := strings.Index(name, "@"); i >= 0 {
		ref.Digest = name[i+1:]
		name = name[:i]
	}
	if i := strings.LastIndex(name, ":"); i >= 0 && !strings.Contains(name[i:], "/") {
		ref.Tag = name[i+1:]
		name = name[:i]
	}
	parts := strings.SplitN(name, "/", 2)
	if len(parts) == 2 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost") {
		ref.Registry, ref.Path = parts[0], parts[1]
	} else {
		ref.Registry, ref.Path = "docker.io", name
	}
	if ref.Registry == "docker.io" && !strings.Contains(ref.Path, "/") {
		ref.Path = "library/" + ref.Path
	}
	if ref.Tag == "" && ref.Digest == "" {
		ref.Tag = "latest"
	}
	return ref
}

// PullError explains why a simulated pull fails.
type PullError struct {
	Message string
}

func (e *PullError) Error() string { return e.Message }

var badWords = regexp.MustCompile(`(?i)(doesnotexist|does-not-exist|nonexistent|non-existent|invalid|notfound|typo)`)

// Reference returns the tag or, if set, the digest of the reference.
func (r ImageRef) Reference() string {
	if r.Digest != "" {
		return r.Digest
	}
	return r.Tag
}

func errImageNotFound(ref ImageRef) error {
	return &PullError{Message: fmt.Sprintf("rpc error: code = NotFound desc = failed to pull and unpack image %q: failed to resolve reference %q: %s: not found", ref.Full(), ref.Full(), ref.Full())}
}

func errImageAccessDenied(ref ImageRef) error {
	return &PullError{Message: fmt.Sprintf("failed to pull and unpack image %q: failed to resolve reference %q: pull access denied, repository does not exist or may require authorization: server message: insufficient_scope: authorization failed", ref.Full(), ref.Full())}
}

// catalogProfile returns the catalog entry of the repository (ignoring the
// tag) or nil.
func catalogProfile(ref ImageRef) *ImageProfile {
	for _, p := range catalog {
		if p.Repo == ref.Repo() {
			return p
		}
	}
	return nil
}

// profileOf returns how a (successfully pulled) image behaves: the catalog
// profile of its repository or a generic one.
func profileOf(image string) *ImageProfile {
	if p := catalogProfile(ParseImage(image)); p != nil {
		return p
	}
	return defaultProfile
}

// ResolveImage is the offline decision whether an image can be pulled: it
// uses the built-in catalog and typo heuristics. It returns the profile of an
// image or a PullError.
func ResolveImage(image string) (*ImageProfile, error) {
	if strings.TrimSpace(image) == "" {
		return nil, &PullError{Message: "InvalidImageName"}
	}
	ref := ParseImage(image)
	if p := catalogProfile(ref); p != nil {
		if ref.Digest != "" || p.Tags.MatchString(ref.Tag) {
			return p, nil
		}
		return nil, errImageNotFound(ref)
	}
	if badWords.MatchString(ref.Path) {
		return nil, errImageAccessDenied(ref)
	}
	if badWords.MatchString(ref.Tag) {
		return nil, errImageNotFound(ref)
	}
	// Typos of well known Docker Hub images ("ngnix", "nginxx", "busybx").
	if ref.Registry == "docker.io" {
		name := strings.TrimPrefix(ref.Path, "library/")
		for _, p := range catalog {
			known := strings.TrimPrefix(p.Repo, "docker.io/library/")
			if known == p.Repo || known == name {
				continue
			}
			if d := levenshtein(name, known); d > 0 && d <= 2 && len(name) >= 4 {
				return nil, errImageAccessDenied(ref)
			}
		}
	}
	return defaultProfile, nil
}

func levenshtein(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// RunPlan is the simulated outcome of starting a container.
type RunPlan struct {
	// LongRunning processes keep running until stopped.
	LongRunning bool
	// ExitCode when the process terminates (LongRunning == false).
	ExitCode int32
	// Reason of termination ("Error", "Completed", "OOMKilled").
	Reason string
	// RunFor is how long the process runs before exiting.
	RunFor time.Duration
	// Ports the process listens on.
	Ports []int32
	// Server is the kind of HTTP server, Root its document root, Text its
	// fixed answer.
	Server, Root, Text string `json:",omitempty"`
	// Follow is a file whose new lines become output (tail -f).
	Follow string `json:",omitempty"`
	// Busy processes use a whole CPU.
	Busy bool `json:",omitempty"`
	// NeedStdin processes wait for someone to attach.
	NeedStdin bool `json:",omitempty"`
	// Recheck marks loops that wait for something and are evaluated again.
	Recheck bool `json:",omitempty"`
	// Load is the number of HTTP requests per second sent to Services.
	Load map[string]float64 `json:",omitempty"`
	// StartError is set if the program does not exist in the image.
	StartError string `json:",omitempty"`
}

// planRun computes what the main process of a container does. The result only
// depends on the state of the cluster, nothing runs in the background.
func (c *Cluster) planRun(pod *corev1.Pod, rt *podRT, ct *ctrRT, spec *corev1.Container, env map[string]string, now time.Time) (RunPlan, []logLine, []fsOp) {
	prof := profileOf(ct.Image)
	p := c.newProcess(pod, rt, ct, spec, env, spec.TTY)
	p.main, p.start, p.v, p.hits = true, now, p.v.recorded(), map[string]float64{}
	var out []logLine
	w := &lineWriter{p: p, out: &out}
	plan := RunPlan{LongRunning: true, Ports: prof.Ports, Server: prof.Server}
	switch prof.Server {
	case "nginx", "pause":
	case "httpd":
		plan.Root = "/usr/local/apache2/htdocs"
	}
	exit := func(code int32, reason string, after time.Duration) {
		plan.LongRunning, plan.ExitCode, plan.Reason, plan.RunFor, plan.Ports = false, code, reason, after, nil
	}
	if lim, ok := spec.Resources.Limits[corev1.ResourceMemory]; ok && prof.MemoryMB > 0 && lim.Value() < prof.MemoryMB*1024*1024 {
		p.startLogs(stdio{out: w, err: w})
		exit(137, "OOMKilled", 3*time.Second)
		return plan, out, nil
	}
	argv := slices.Clone(spec.Command)
	if len(argv) == 0 {
		for _, k := range prof.RequiredEnv {
			if _, ok := env[k]; !ok {
				if prof.Logs != nil {
					_, _ = fmt.Fprintln(w, prof.Logs(spec, now)[0])
				}
				_, _ = fmt.Fprintf(w, "%s FATAL: required environment variable %s is not set\nexiting with status 1\n", now.UTC().Format(time.RFC3339), k)
				exit(1, "Error", 2*time.Second)
				return plan, out, nil
			}
		}
		argv = slices.Clone(prof.Entry)
		if len(spec.Args) == 0 {
			argv = append(argv, prof.Cmd...)
		}
	}
	argv = append(argv, spec.Args...)
	for i := range argv {
		argv[i] = expandRefs(argv[i], p.env)
	}
	known := false
	if len(argv) > 0 {
		_, known = commands[path.Base(argv[0])]
	}
	own := len(spec.Command) == 0 && (len(prof.Entry) > 0 || !prof.Shell)
	if !known && len(argv) > 0 && !prof.Shell {
		// The program of the image, called explicitly.
		program, _, _ := strings.Cut(prof.Main, " ")
		own = own || path.Base(argv[0]) == path.Base(program)
	}
	if len(argv) == 0 || !known && (own || prof == defaultProfile || prof.Simulated) || own && prof.Server != "" && prof.Server != "nginx" && len(spec.Args) == 0 {
		// The default server of the image, or a program that is not modelled:
		// it is assumed to run.
		p.startLogs(stdio{out: w, err: w})
		if prof == defaultProfile {
			for _, cp := range spec.Ports {
				plan.Ports = append(slices.Clip(plan.Ports), cp.ContainerPort)
			}
		}
		return plan, out, nil
	}
	if !p.canExec(argv[0]) {
		plan.StartError = fmt.Sprintf("failed to create containerd task: failed to create shim task: OCI runtime create failed: runc create failed: unable to start container process: error during container init: %s", execError(p, argv[0]))
		exit(128, "StartError", 0)
		return plan, nil, nil
	}
	std := stdio{out: w, err: w}
	if !spec.Stdin {
		std.in = bufio.NewReader(strings.NewReader(""))
	}
	if n := path.Base(argv[0]); known && !strings.Contains(argv[0], "/") || known && hasTool(prof, n) {
		argv[0] = n
	}
	code := p.call(argv, std)
	w.flush()
	plan.Ports, plan.Server, plan.Root, plan.Text, plan.Follow = p.ports, p.server, p.docRoot, p.env["ECHO_TEXT"], p.follow
	ops := *p.v.rec
	switch {
	case p.needStdin:
		plan.NeedStdin = true
		return plan, nil, nil
	case p.oom:
		exit(137, "OOMKilled", p.off)
	case p.endless:
		plan.Busy = p.busy || p.steps > maxSteps && p.off < 2*time.Minute
		plan.Recheck = p.waits && p.server == "" && p.follow == ""
		for k, n := range p.hits {
			if plan.Load == nil {
				plan.Load = map[string]float64{}
			}
			plan.Load[k] = n / max(p.off.Seconds(), 1)
		}
	case code != 0:
		exit(int32(code), "Error", max(p.off, time.Second))
	default:
		exit(0, "Completed", max(p.off, time.Second))
	}
	return plan, out, ops
}

func execError(p *process, name string) string {
	if strings.Contains(name, "/") {
		return fmt.Sprintf("exec: %q: stat %s: no such file or directory", name, name)
	}
	return fmt.Sprintf("exec: %q: executable file not found in $PATH", name)
}

func nginxLogs(_ *corev1.Container, t time.Time) []string {
	d := t.UTC().Format("2006/01/02 15:04:05")
	return []string{
		"/docker-entrypoint.sh: /docker-entrypoint.d/ is not empty, will attempt to perform configuration",
		"/docker-entrypoint.sh: Looking for shell scripts in /docker-entrypoint.d/",
		"/docker-entrypoint.sh: Launching /docker-entrypoint.d/10-listen-on-ipv6-by-default.sh",
		"10-listen-on-ipv6-by-default.sh: info: Getting the checksum of /etc/nginx/conf.d/default.conf",
		"10-listen-on-ipv6-by-default.sh: info: Enabled listen on IPv6 in /etc/nginx/conf.d/default.conf",
		"/docker-entrypoint.sh: Configuration complete; ready for start up",
		d + " [notice] 1#1: using the \"epoll\" event method",
		d + " [notice] 1#1: nginx/1.27.3 (simulated by kubedrill)",
		d + " [notice] 1#1: start worker processes",
		d + " [notice] 1#1: start worker process 29",
	}
}

func redisLogs(_ *corev1.Container, t time.Time) []string {
	d := t.UTC().Format("02 Jan 2006 15:04:05.000")
	return []string{
		"1:C " + d + " * oO0OoO0OoO0Oo Redis is starting oO0OoO0OoO0Oo",
		"1:M " + d + " * Running mode=standalone, port=6379. (simulated by kubedrill)",
		"1:M " + d + " * Ready to accept connections tcp",
	}
}

func postgresLogs(_ *corev1.Container, t time.Time) []string {
	d := t.UTC().Format("2006-01-02 15:04:05.000 UTC")
	return []string{
		"PostgreSQL Database directory appears to contain a database; Skipping initialization",
		d + " [1] LOG:  starting PostgreSQL (simulated by kubedrill)",
		d + " [1] LOG:  listening on IPv4 address \"0.0.0.0\", port 5432",
		d + " [1] LOG:  database system is ready to accept connections",
	}
}

func demoAPILogs(_ *corev1.Container, t time.Time) []string {
	ts := func(off int, msg string) string {
		return t.Add(time.Duration(off)*time.Millisecond).UTC().Format(time.RFC3339) + " " + msg
	}
	return []string{
		ts(0, "INFO demo-api v1.4.2 starting (simulated by kubedrill)"),
		ts(40, "INFO loading configuration from environment"),
		ts(95, "INFO connected to database"),
		ts(110, "INFO listening on :8080 (health: /healthz, readiness: /ready)"),
	}
}

func genericServerLogs(name string, port int32) func(*corev1.Container, time.Time) []string {
	return func(_ *corev1.Container, t time.Time) []string {
		ts := t.UTC().Format(time.RFC3339)
		return []string{
			fmt.Sprintf("%s [INFO] %s starting (simulated by kubedrill)", ts, name),
			fmt.Sprintf("%s [INFO] listening on port %d", ts, port),
		}
	}
}
