package exam

import (
	"regexp"
	"strings"
)

// CKA check points, ported from command-drills/src/exam/grade-cka.ts of the
// ITDrills website (same ids, see testdata/fixtures/cka.json).

const (
	controller = "http://ingress-nginx-controller.ingress-nginx"
	deployer   = "--as=system:serviceaccount:ops:deployer"
	// jsSpace is \s of JavaScript, which also knows Unicode spaces.
	jsSpace = `[\t\n\v\f\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}]`
)

var monitoring = []string{"--as=anna", "--as-group=monitoring"}

var (
	oomKilled   = regexp.MustCompile(`^OOMKilled(` + jsSpace + `+OOMKilled)*$`)
	podName     = regexp.MustCompile(`^[a-z0-9-]+$`)
	podSuffix   = regexp.MustCompile(`-[a-z0-9]{5}$`)
	spaces      = regexp.MustCompile(jsSpace + `+`)
	spacesSlash = regexp.MustCompile(`(?:` + jsSpace + `|/)+`)
	baseImage   = regexp.MustCompile(`(?m)^ +image: nginx:1\.27$`)
	baseReplica = regexp.MustCompile(`(?m)^ +replicas: 1$`)
	wordProd    = regexp.MustCompile(`\bprod\b`)
	word3       = regexp.MustCompile(`\b3\b`)
)

func execIn(ns, from string, command ...string) []string {
	return append([]string{"exec", "-n", ns, "deploy/" + from, "--"}, command...)
}

func wget(ns, from, url string) []string {
	return execIn(ns, from, "wget", "-qO-", "-T", "2", url)
}

func curl(ns, from, url, host string) []string {
	args := []string{"curl", "-s", "-m", "3"}
	if host != "" {
		args = append(args, "-H", "Host: "+host)
	}
	return execIn(ns, from, append(args, url)...)
}

// yes is r?.stdout.trim() === "yes" (the exit code does not matter).
func yes(r *Result) bool { return r != nil && trimJS(r.Stdout) == "yes" }

// replicaSet is the pod name without the random end: the same ReplicaSet,
// also after a Pod was moved.
func replicaSet(pod string) string { return podSuffix.ReplaceAllString(pod, "") }

// option is the value of an option like --data-dir=/var/lib/etcd in the
// command of a static Pod.
func option(pods *Result, name string) (string, bool) {
	prefix := "--" + name + "="
	for _, p := range items(parseJSON(pods)) {
		for _, c := range p.G("spec", "containers").Arr() {
			for _, a := range append(c.G("command").Arr(), c.G("args").Arr()...) {
				if s, ok := a.Str(); ok && strings.HasPrefix(s, prefix) {
					return s[len(prefix):], true
				}
			}
		}
	}
	return "", false
}

// policies of one kind that apply to Pods with these labels.
func policies(list *Result, kind string, labels map[string]string) []V {
	return filter(items(parseJSON(list)), func(p V) bool {
		var def []string
		switch {
		case kind == "Ingress":
			def = []string{"Ingress"}
		case p.G("spec", "egress").Truthy():
			def = []string{"Ingress", "Egress"}
		}
		return includesStr(p.G("spec", "policyTypes"), def, kind) && selects(p.G("spec", "podSelector"), labels)
	})
}

// gpuAffinity: a required node affinity in which every term asks for gpu=true.
func gpuAffinity(pod V) bool {
	terms := pod.G("affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms").Arr()
	return len(terms) > 0 && every(terms, func(t V) bool {
		return some(t.G("matchExpressions").Arr(), func(e V) bool {
			return e.G("key").Is("gpu") && e.G("operator").Is("In") && e.G("values").LenIs(1) && e.G("values").I(0).Is("true")
		})
	})
}

func tolerates(pod V) bool {
	return some(pod.G("tolerations").Arr(), func(t V) bool {
		effect := !t.G("effect").Truthy() || t.G("effect").Is("NoSchedule")
		if t.G("operator").Is("Exists") {
			return effect && (!t.G("key").Truthy() || t.G("key").Is("gpu"))
		}
		return effect && t.G("key").Is("gpu") && t.G("value").Is("true")
	})
}

// trimSlashJS is s.replace(/(.)\/$/, "$1"); "." does not match line ends.
func trimSlashJS(s string) string {
	if len(s) >= 2 && strings.HasSuffix(s, "/") && !strings.ContainsAny(s[len(s)-2:len(s)-1], "\n\r") {
		return trimSlash(s)
	}
	return s
}

// ge is (x ?? 0) >= n for numbers.
func ge(x V, n float64) bool {
	v, ok := x.Or(of(0.0)).Num()
	return ok && v >= n
}

func onlyPort(rules []V, port float64) bool {
	return len(rules) > 0 && every(rules, func(r V) bool {
		n, _ := r.G("ports").Len()
		return n > 0 && every(r.G("ports").Arr(), func(x V) bool {
			return x.G("port").IsNum(port) && !x.G("endPort").Truthy() && x.G("protocol").Or(of("TCP")).Is("TCP")
		})
	})
}

func ingressRules(list []V) []V {
	var rules []V
	for _, p := range list {
		rules = append(rules, p.G("spec", "ingress").Arr()...)
	}
	return rules
}

var ckaGraders = map[string]Grader{
	"db-crash": {
		Commands: [][]string{get("kunden", "deploy", "kunden-db")},
		Check: func(out []Result, _ Files) map[string]bool {
			d := parseJSON(res(out, 0))
			c := named(d, "postgres")
			var env V
			for _, e := range c.G("env").Arr() {
				if e.G("name").Is("POSTGRES_PASSWORD") {
					env = e
					break
				}
			}
			ref := env.G("valueFrom", "secretKeyRef")
			fromAll := !env.Truthy() && some(c.G("envFrom").Arr(), func(e V) bool {
				return e.G("secretRef", "name").Is("kunden-db") && e.G("prefix").Is("POSTGRES_")
			})
			return map[string]bool{
				"secret":  (ref.G("name").Is("kunden-db") && ref.G("key").Is("password")) || fromAll,
				"running": rolledOut(d, 1),
			}
		},
	},

	"pending-report": {
		Commands: [][]string{get("berichte", "deploy", "bericht")},
		Check: func(out []Result, _ Files) map[string]bool {
			d := parseJSON(res(out, 0))
			requests := named(d, "bericht").G("resources", "requests")
			return map[string]bool{
				"cpu":     millicores(requests.G("cpu")) == 500,
				"memory":  mebibytes(requests.G("memory")) == 512,
				"running": rolledOut(d, 2),
			}
		},
	},

	"out-of-memory": {
		Commands: [][]string{get("bilder", "deploy", "thumbnailer"), get("bilder", "pods", "-l", "app=thumbnailer")},
		Reads:    []string{"grund.txt"},
		Check: func(out []Result, files Files) map[string]bool {
			d := parseJSON(res(out, 0))
			pods := filter(items(parseJSON(res(out, 1))), alive)
			return map[string]bool{
				// jsonpath with .. may find the reason in state and lastState at once
				"reason": oomKilled.MatchString(trimJS(files["grund.txt"])),
				"limit":  mebibytes(named(d, "thumbnailer").G("resources", "limits", "memory")) == 1024,
				"running": rolledOut(d, 1) && len(pods) == 1 && every(pods, func(p V) bool {
					return ready(p) && every(p.G("status", "containerStatuses").Arr(), func(s V) bool { return s.G("restartCount").IsNum(0) })
				}),
			}
		},
	},

	"ingress-503": {
		Commands: [][]string{curl("portal", "portal", controller, "portal.example.com"), get("portal", "ingress", "portal"), get("portal", "service", "portal"), get("portal", "deploy", "portal")},
		Check: func(out []Result, _ Files) map[string]bool {
			var paths []V
			for _, r := range parseJSON(res(out, 1)).G("spec", "rules").Arr() {
				if r.G("host").Is("portal.example.com") {
					paths = append(paths, r.G("http", "paths").Arr()...)
				}
			}
			svc := parseJSON(res(out, 2)).G("spec")
			d := parseJSON(res(out, 3))
			c := containersOf(d)
			port := svc.G("ports").I(0)
			return map[string]bool{
				"answer": says(res(out, 0), "<h1>Portal</h1>"),
				"ingress": len(paths) > 0 && every(paths, func(p V) bool {
					s := p.G("backend", "service")
					return s.G("name").Is("portal") && s.G("port", "number").IsNum(80)
				}),
				"unchanged": svc.G("selector").Stringify() == `{"app":"portal"}` && svc.G("ports").LenIs(1) && port.G("port").IsNum(80) &&
					(port.G("targetPort").IsNum(80) || port.G("targetPort").Undef()) &&
					rolledOut(d, 2) && len(c) == 1 && image(c[0].G("image")) == "nginx:1.28" && d.G("spec", "template", "metadata", "labels").Stringify() == `{"app":"portal"}`,
			}
		},
	},

	"top-memory": {
		Commands: [][]string{{"top", "pod", "-n", "metrik", "--sort-by=memory", "--no-headers"}},
		Reads:    []string{"top-pod.txt"},
		Check: func(out []Result, files Files) map[string]bool {
			first := ""
			if top := res(out, 0); succeeded(top) {
				line := strings.Split(trimJS(top.Stdout), "\n")[0]
				first = spaces.Split(line, -1)[0]
			}
			text := trimJS(files["top-pod.txt"])
			right := func(name string) bool {
				return first != "" && podName.MatchString(name) && replicaSet(name) == replicaSet(first) && name != replicaSet(name)
			}
			found := false
			for _, w := range spacesSlash.Split(text, -1) {
				if right(w) {
					found = true
				}
			}
			return map[string]bool{"found": found, "only": right(text)}
		},
	},

	"control-plane": {
		Commands: [][]string{get("kube-system", "pods", "-l", "component=kube-apiserver"), get("kube-system", "pods", "-l", "component=etcd")},
		Reads:    []string{"service-cidr.txt", "etcd-daten.txt"},
		Check: func(out []Result, files Files) map[string]bool {
			cidr, hasCIDR := option(res(out, 0), "service-cluster-ip-range")
			dir, hasDir := option(res(out, 1), "data-dir")
			return map[string]bool{
				"cidr": hasCIDR && trimJS(files["service-cidr.txt"]) == cidr,
				"etcd": hasDir && trimSlashJS(trimJS(files["etcd-daten.txt"])) == dir,
			}
		},
	},

	"deployer-rights": {
		Commands: [][]string{{"auth", "can-i", "--list", "-n", "ops", deployer}, {"auth", "can-i", "--list", "-n", "default", deployer}, get("ops", "serviceaccount", "deployer")},
		Check: func(out []Result, _ Files) map[string]bool {
			there := !parseJSON(res(out, 2)).Undef()
			here := rights(res(out, 0))
			var verbs []string
			for _, x := range here {
				if x.resource == "deployments.apps" && !x.limited {
					verbs = x.verbs
					break
				}
			}
			may := func(verb string) bool { return contains(verbs, verb) || contains(verbs, "*") }
			manage := there && may("get") && may("list") && may("create") && may("update") && may("patch")
			onlyDeployments := true
			for _, x := range here {
				if x.resource != "deployments.apps" {
					onlyDeployments = false
				}
			}
			return map[string]bool{
				"account":      there,
				"manage":       manage,
				"delete":       manage && !may("delete") && !may("deletecollection"),
				"nothing-else": succeeded(res(out, 0)) && succeeded(res(out, 1)) && onlyDeployments && len(rights(res(out, 1))) == 0,
			}
		},
	},

	"node-readers": {
		Commands: [][]string{
			append([]string{"auth", "can-i", "list", "nodes"}, monitoring...),
			append([]string{"auth", "can-i", "delete", "nodes"}, monitoring...),
			append([]string{"auth", "can-i", "list", "pods", "-A"}, monitoring...),
			{"auth", "can-i", "list", "nodes", "--as=anna"},
			{"get", "clusterrole", "node-reader", "-o", "json"},
		},
		Check: func(out []Result, _ Files) map[string]bool {
			rules := parseJSON(res(out, 4)).G("rules").Arr()
			reading := len(rules) > 0 && every(rules, func(r V) bool {
				n, _ := r.G("nonResourceURLs").Len()
				return every(r.G("resources").Arr(), func(x V) bool { return x.Is("nodes") }) && n == 0 &&
					every(r.G("verbs").Arr(), func(v V) bool { return contains([]string{"get", "list", "watch"}, v.String()) && !v.Undef() })
			})
			list := yes(res(out, 0))
			alone := res(out, 3)
			return map[string]bool{
				"list":      list,
				"read-only": list && reading && !yes(res(out, 1)) && !yes(res(out, 2)),
				"group":     list && alone != nil && trimJS(alone.Stdout) == "no",
			}
		},
	},

	"kustomize-prod": {
		Commands: [][]string{get("shop", "deploy", "shop"), get("shop", "service", "shop")},
		Reads:    []string{"shop/base/deployment.yaml", "shop/overlays/prod/kustomization.yaml"},
		Check: func(out []Result, files Files) map[string]bool {
			d := parseJSON(res(out, 0))
			base := files["shop/base/deployment.yaml"]
			overlay := files["shop/overlays/prod/kustomization.yaml"]
			return map[string]bool{
				"running": rolledOut(d, 3) && image(named(d, "web").G("image")) == "nginx:1.28",
				"labels":  d.G("metadata", "labels", "env").Is("prod") && parseJSON(res(out, 1)).G("metadata", "labels", "env").Is("prod"),
				"overlay": mlTest(baseImage, base) && mlTest(baseReplica, base) && !strings.Contains(base, "env") &&
					strings.Contains(overlay, "1.28") && wordProd.MatchString(overlay) && word3.MatchString(overlay),
			}
		},
	},

	"backup-crd": {
		Commands: [][]string{{"get", "crd", "backups.ops.example.com", "-o", "json"}, {"get", "backups.ops.example.com", "nachts", "-n", "backup", "-o", "json"}},
		Check: func(out []Result, _ Files) map[string]bool {
			spec := parseJSON(res(out, 1)).G("spec")
			return map[string]bool{
				"crd": some(parseJSON(res(out, 0)).G("status", "conditions").Arr(), func(c V) bool {
					return c.G("type").Is("Established") && c.G("status").Is("True")
				}),
				"backup": cron(spec.G("schedule")) == "0 3 * * *" && spec.G("retain").IsNum(7),
			}
		},
	},

	"node-maintenance": {
		Commands: [][]string{get("wartung", "pdb", "kasse"), get("wartung", "pods", "-l", "app=kasse"), get("wartung", "deploy", "kasse"), {"get", "node", "kubedrill-worker2", "-o", "json"}},
		Check: func(out []Result, _ Files) map[string]bool {
			budget := parseJSON(res(out, 0)).G("spec")
			pods := filter(items(parseJSON(res(out, 1))), alive)
			d := parseJSON(res(out, 2))
			preference := d.G("spec", "template", "spec", "affinity", "nodeAffinity", "preferredDuringSchedulingIgnoredDuringExecution").I(0).G("preference")
			prefers := strings.Contains(preference.Or(of(map[string]any{})).Stringify(), "kubedrill-worker2")
			n := parseJSON(res(out, 3))
			return map[string]bool{
				"budget": !budget.Undef() && selects(budget.G("selector"), map[string]string{"app": "kasse"}) &&
					(budget.G("minAvailable").IsNum(2) || budget.G("maxUnavailable").IsNum(1)),
				"drained": rolledOut(d, 3) && prefers && len(pods) == 3 && every(pods, func(p V) bool {
					return ready(p) && !p.G("spec", "nodeName").Is("kubedrill-worker2")
				}),
				"open": !n.Undef() && !n.G("spec", "unschedulable").Truthy() && !some(n.G("spec", "taints").Arr(), func(t V) bool {
					return t.G("key").Is("node.kubernetes.io/unschedulable")
				}),
			}
		},
	},

	"api-policy": {
		Commands: [][]string{get("lager", "networkpolicy"), wget("lager", "inventur", "http://api.lager"), wget("lager", "frontend", "http://api.lager"), wget("beobachtung", "prom", "http://api.lager"), get("lager", "pods", "-l", "app=api")},
		Check: func(out []Result, _ Files) map[string]bool {
			onAPI := policies(res(out, 0), "Ingress", map[string]string{"app": "api"})
			// "blocked" must come from a policy, not from a missing API
			there := some(items(parseJSON(res(out, 4))), ready)
			return map[string]bool{
				"blocked":    len(onAPI) > 0 && there && failed(res(out, 1)),
				"frontend":   succeeded(res(out, 2)),
				"monitoring": succeeded(res(out, 3)),
				"port":       onlyPort(ingressRules(onAPI), 80),
			}
		},
	},

	"egress-dns": {
		Commands: [][]string{
			get("abrechnung", "networkpolicy"),
			execIn("abrechnung", "abrechnung", "nslookup", "zahlung"),
			wget("abrechnung", "abrechnung", "http://zahlung"),
			wget("abrechnung", "abrechnung", controller),
			curl("abrechnung", "zahlung", controller, ""),
		},
		Check: func(out []Result, _ Files) map[string]bool {
			payment := res(out, 2)
			return map[string]bool{
				// "blocked" must come from a policy: the same address answers another Pod
				"blocked": len(policies(res(out, 0), "Egress", map[string]string{"app": "abrechnung"})) > 0 && failed(res(out, 3)) && succeeded(res(out, 4)),
				"dns":     succeeded(res(out, 1)),
				"payment": succeeded(payment) && strings.Contains(payment.Stdout, "<h1>Zahlung</h1>"),
			}
		},
	},

	"nodeport": {
		Commands: [][]string{get("kiosk", "service", "kiosk-extern"), get("kiosk", "pods", "-l", "app=kiosk"), curl("kiosk", "kiosk", "http://172.18.0.3:30080", "")},
		Check: func(out []Result, _ Files) map[string]bool {
			spec := parseJSON(res(out, 0)).G("spec")
			var port V
			for _, p := range spec.G("ports").Arr() {
				if p.G("nodePort").IsNum(30080) {
					port = p
					break
				}
			}
			pods := filter(items(parseJSON(res(out, 1))), ready)
			return map[string]bool{
				"service": spec.G("type").Is("NodePort") && !port.Undef() && port.G("targetPort").Or(port.G("port")).IsNum(80) &&
					len(pods) > 0 && every(pods, func(p V) bool { return matches(spec.G("selector"), p.G("metadata", "labels")) }),
				"answer": says(res(out, 2), "<h1>Kiosk</h1>"),
			}
		},
	},

	"ingress-paths": {
		Commands: [][]string{get("handbuch", "ingress", "intern"), curl("handbuch", "web", controller+"/", "intern.example.com"), curl("handbuch", "web", controller+"/handbuch", "intern.example.com")},
		Check: func(out []Result, _ Files) map[string]bool {
			there := parseJSON(res(out, 0)).G("spec", "ingressClassName").Is("nginx")
			return map[string]bool{
				"web":      there && says(res(out, 1), "<h1>Start</h1>"),
				"handbuch": there && says(res(out, 2), "<h1>Handbuch</h1>"),
			}
		},
	},

	"gpu-node": {
		Commands: [][]string{{"get", "node", "kubedrill-worker3", "-o", "json"}, get("training", "deploy", "trainer"), get("training", "pods", "-l", "app=trainer")},
		Check: func(out []Result, _ Files) map[string]bool {
			d := parseJSON(res(out, 1))
			pod := d.G("spec", "template", "spec")
			pods := filter(items(parseJSON(res(out, 2))), alive)
			return map[string]bool{
				"taint": some(parseJSON(res(out, 0)).G("spec", "taints").Arr(), func(t V) bool {
					return t.G("key").Is("gpu") && t.G("value").Is("true") && t.G("effect").Is("NoSchedule")
				}),
				"selector": pod.G("nodeSelector", "gpu").Is("true") || gpuAffinity(pod),
				"running": tolerates(pod) && rolledOut(d, 2) && len(pods) == 2 && every(pods, func(p V) bool {
					return ready(p) && p.G("spec", "nodeName").Is("kubedrill-worker3")
				}),
			}
		},
	},

	"team-limits": {
		Commands: [][]string{get("team-a", "limitrange", "standard"), get("team-a", "resourcequota", "team-a"), get("team-a", "deploy", "rechner"), get("team-a", "pods", "-l", "app=rechner")},
		Check: func(out []Result, _ Files) map[string]bool {
			var limit V
			for _, l := range parseJSON(res(out, 0)).G("spec", "limits").Arr() {
				if l.G("type").Is("Container") {
					limit = l
					break
				}
			}
			pair := func(r V, cpu, mi float64) bool {
				return millicores(r.G("cpu")) == cpu && mebibytes(r.G("memory")) == mi
			}
			pods := filter(items(parseJSON(res(out, 3))), alive)
			defaulted := func(c V) bool {
				return pair(c.G("resources", "requests"), 100, 128) && pair(c.G("resources", "limits"), 200, 256)
			}
			return map[string]bool{
				"defaults": pair(limit.G("defaultRequest"), 100, 128) && pair(limit.G("default"), 200, 256),
				"quota":    parseJSON(res(out, 1)).G("spec", "hard", "pods").String() == "4",
				"pods": rolledOut(parseJSON(res(out, 2)), 2) && len(pods) == 2 && every(pods, func(p V) bool {
					return ready(p) && every(p.G("spec", "containers").Arr(), defaulted)
				}),
			}
		},
	},

	"autoscale": {
		Commands: [][]string{get("api", "hpa", "api"), get("api", "deploy", "api")},
		Check: func(out []Result, _ Files) map[string]bool {
			spec := parseJSON(res(out, 0)).G("spec")
			var cpu V
			for _, m := range spec.G("metrics").Arr() {
				if m.G("type").Is("Resource") && m.G("resource", "name").Is("cpu") {
					cpu = m.G("resource", "target")
					break
				}
			}
			aims := spec.G("scaleTargetRef", "kind").Is("Deployment") && spec.G("scaleTargetRef", "name").Is("api")
			return map[string]bool{
				"range":   aims && spec.G("minReplicas").IsNum(2) && spec.G("maxReplicas").IsNum(5),
				"target":  aims && cpu.G("type").Is("Utilization") && cpu.G("averageUtilization").IsNum(60),
				"running": ge(parseJSON(res(out, 1)).G("status", "readyReplicas"), 2),
			}
		},
	},

	"static-volume": {
		Commands: [][]string{{"get", "pv", "archiv-pv", "-o", "json"}, get("archiv", "pvc", "archiv"), get("archiv", "deploy", "archiv")},
		Check: func(out []Result, _ Files) map[string]bool {
			pv := parseJSON(res(out, 0)).G("spec")
			pvc := parseJSON(res(out, 1))
			hostPath := pv.G("hostPath", "path").Or(of("")).String()
			modes := pv.G("accessModes")
			return map[string]bool{
				"volume": mebibytes(pv.G("capacity", "storage")) == 1024 && modes.IsArr() && joinJS(modes.Arr(), ",") == "ReadWriteOnce" &&
					trimSlashJS(hostPath) == "/srv/archiv" && pv.G("persistentVolumeReclaimPolicy").Is("Retain"),
				"bound": pvc.G("status", "phase").Is("Bound") && pvc.G("spec", "volumeName").Is("archiv-pv") && pvc.G("spec", "storageClassName").Is("manual") &&
					mebibytes(pvc.G("spec", "resources", "requests", "storage")) == 1024,
				"running": rolledOut(parseJSON(res(out, 2)), 1),
			}
		},
	},

	"default-class": {
		Commands: [][]string{{"get", "storageclass", "-o", "json"}, get("speicher", "pvc", "puffer")},
		Check: func(out []Result, _ Files) map[string]bool {
			all := items(parseJSON(res(out, 0)))
			var fast V
			for _, c := range all {
				if c.G("metadata", "name").Is("schnell") {
					fast = c
					break
				}
			}
			defaults := pluck(filter(all, func(c V) bool {
				return c.G("metadata", "annotations", "storageclass.kubernetes.io/is-default-class").Is("true")
			}), "metadata")
			names := make([]V, len(defaults))
			for i, m := range defaults {
				names[i] = m.G("name")
			}
			pvc := parseJSON(res(out, 1))
			return map[string]bool{
				"class":   fast.G("provisioner").Is("rancher.io/local-path") && fast.G("volumeBindingMode").Is("Immediate") && fast.G("allowVolumeExpansion").IsTrue(),
				"default": joinJS(names, ",") == "schnell",
				"claim":   pvc.G("spec", "storageClassName").Is("schnell") && pvc.G("status", "phase").Is("Bound") && mebibytes(pvc.G("spec", "resources", "requests", "storage")) == 1024,
			}
		},
	},
}
