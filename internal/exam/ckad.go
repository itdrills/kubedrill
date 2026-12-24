package exam

import (
	"math"
	"regexp"
	"sort"
	"strings"
)

// CKAD check points, ported from command-drills/src/exam/grade.ts of the
// ITDrills website. Task and check ids must stay the same; the fixtures in
// testdata/fixtures/ckad.json make sure both implementations agree.

const (
	display     = "--as=system:serviceaccount:status:display"
	importError = "ERROR line 4211: unknown currency XTS"
)

func nc(from, port string) []string {
	return []string{"exec", "-n", "data", "deploy/" + from, "--", "nc", "-zv", "-w", "2", "db", port}
}

func visit(url, host string) []string {
	return []string{"exec", "-n", "store", "deploy/web", "--", "curl", "-s", "-m", "3", "-H", "Host: " + host, "http://ingress-nginx-controller.ingress-nginx" + url}
}

var (
	dateCommand = regexp.MustCompile(`^((/bin/)?sh -c )?(/bin/)?date$`)
	utcZone     = regexp.MustCompile(`^(Etc/)?UTC$`)
	ingressV1   = regexp.MustCompile(`(?m)^apiVersion: *["']?networking\.k8s\.io/v1["']? *$`)
)

// mlTest is a test with a multi-line JavaScript regular expression: there,
// ^ and $ also match at \r, U+2028 and U+2029.
func mlTest(re *regexp.Regexp, text string) bool {
	return re.MatchString(strings.NewReplacer("\r", "\n", "\u2028", "\n", "\u2029", "\n").Replace(text))
}

// includesStr is list.includes(s) for an array value or, if it is nullish,
// a default list.
func includesStr(list V, def []string, s string) bool {
	if list.Nullish() {
		for _, d := range def {
			if d == s {
				return true
			}
		}
		return false
	}
	return some(list.Arr(), func(x V) bool { return x.Is(s) })
}

// includesV is list.includes(x) with strict equality.
func includesV(list []V, x V) bool { return some(list, func(e V) bool { return strictEq(e, x) }) }

// pluck maps objects to one of their fields.
func pluck(list []V, key string) []V {
	out := make([]V, 0, len(list))
	for _, x := range list {
		out = append(out, x.G(key))
	}
	return out
}

// gt0 is (x ?? 0) > 0 for numbers.
func gt0(x V) bool {
	n, ok := x.Or(of(0.0)).Num()
	return ok && n > 0
}

// stripSlash is s.replace(/\/$/, "").
func stripSlash(x V) string { return strings.TrimSuffix(x.String(), "/") }

var ckadGraders = map[string]Grader{
	"nightly-export": {
		Commands: [][]string{get("reports", "cronjob", "export")},
		Check: func(out []Result, _ Files) map[string]bool {
			spec := parseJSON(res(out, 0)).G("spec")
			pod := spec.G("jobTemplate", "spec", "template", "spec")
			c := pod.G("containers").I(0)
			command := joinJS(append(c.G("command").Arr(), c.G("args").Arr()...), " ")
			tz := spec.G("timeZone")
			return map[string]bool{
				// 02 and 2 are the same minute or hour; a time zone would move the run
				"schedule":    cron(spec.G("schedule")) == "15 2 * * *" && !spec.G("suspend").Truthy() && (!tz.Truthy() || utcZone.MatchString(tz.String())),
				"concurrency": spec.G("concurrencyPolicy").Is("Forbid"),
				"history":     spec.G("successfulJobsHistoryLimit").IsNum(2),
				"container":   pod.G("containers").LenIs(1) && image(c.G("image")) == "busybox:1.37" && dateCommand.MatchString(command),
			}
		},
	},

	"canary-release": {
		Commands: [][]string{get("checkout", "pods"), get("checkout", "deploy", "shop-v2"), get("checkout", "service", "shop")},
		Check: func(out []Result, _ Files) map[string]bool {
			pods := items(parseJSON(res(out, 0)))
			service := parseJSON(res(out, 2)).G("spec")
			hasNew := func(containers V) bool {
				return some(containers.Arr(), func(c V) bool { return image(c.G("image")) == "nginx:1.28" })
			}
			behind := filter(pods, func(p V) bool {
				return ready(p) && service.G("selector").Truthy() && matches(service.G("selector"), p.G("metadata", "labels"))
			})
			d := parseJSON(res(out, 1))
			port := service.G("ports").I(0)
			return map[string]bool{
				"version": !d.Undef() && hasNew(d.G("spec", "template", "spec", "containers")) && gt0(d.G("status", "readyReplicas")),
				"share":   len(behind) > 0 && len(filter(behind, func(p V) bool { return hasNew(p.G("spec", "containers")) }))*5 == len(behind),
				"total":   len(filter(pods, alive)) == 5 && len(filter(pods, ready)) == 5,
				"service": service.G("selector").Stringify() == `{"app":"shop"}` && service.G("ports").LenIs(1) && port.G("port").IsNum(80) &&
					(port.G("targetPort").IsNum(80) || port.G("targetPort").Undef()),
			}
		},
	},

	"no-root": {
		Commands: [][]string{get("accounts", "deploy", "accounts"), get("accounts", "pods")},
		Check: func(out []Result, _ Files) map[string]bool {
			d := parseJSON(res(out, 0))
			pod := d.G("spec", "template", "spec")
			containers := append(pod.G("containers").Arr(), pod.G("initContainers").Arr()...)
			both := every([]V{of("web"), of("sync")}, func(n V) bool {
				return some(containers, func(c V) bool { return strictEq(c.G("name"), n) })
			})
			all := func(ok func(V) bool) bool { return both && every(containers, ok) }
			running := filter(items(parseJSON(res(out, 1))), func(p V) bool {
				return ready(p) && matches(d.G("spec", "selector", "matchLabels"), p.G("metadata", "labels"))
			})
			return map[string]bool{
				"user": all(func(c V) bool {
					return c.G("securityContext", "runAsUser").Or(pod.G("securityContext", "runAsUser")).IsNum(1000)
				}),
				"escalation": all(func(c V) bool { return c.G("securityContext", "allowPrivilegeEscalation").IsFalse() }),
				"capabilities": all(func(c V) bool {
					caps := c.G("securityContext", "capabilities")
					drops := some(caps.G("drop").Arr(), func(x V) bool { return strings.ToUpper(x.String()) == "ALL" })
					n, ok := caps.G("add").Len()
					return drops && (!ok || n == 0)
				}),
				"running": both && d.G("spec", "replicas").IsNum(2) && d.G("status", "updatedReplicas").IsNum(2) && d.G("status", "readyReplicas").IsNum(2) && len(running) == 2,
			}
		},
	},

	"db-access": {
		Commands: [][]string{get("data", "networkpolicy"), nc("api", "5432"), nc("web", "5432"), get("data", "deploy", "web"), get("data", "pods", "-l", "app=db")},
		Check: func(out []Result, _ Files) map[string]bool {
			all := items(parseJSON(res(out, 0)))
			ingress := filter(all, func(p V) bool { return includesStr(p.G("spec", "policyTypes"), []string{"Ingress"}, "Ingress") })
			egress := filter(all, func(p V) bool { return includesStr(p.G("spec", "policyTypes"), nil, "Egress") })
			onDB := filter(ingress, func(p V) bool { return selects(p.G("spec", "podSelector"), map[string]string{"app": "db"}) })
			var rules []V
			for _, p := range onDB {
				rules = append(rules, p.G("spec", "ingress").Arr()...)
			}
			only5432 := func(r V) bool {
				n, _ := r.G("ports").Len()
				return n > 0 && every(r.G("ports").Arr(), func(x V) bool {
					return x.G("port").IsNum(5432) && !x.G("endPort").Truthy() && x.G("protocol").Or(of("TCP")).Is("TCP")
				})
			}
			labels := []map[string]string{{"app": "api", "role": "api"}, {"app": "web", "role": "web"}}
			// "blocked" must come from a policy, not from a missing database or client
			readyReplicas, _ := parseJSON(res(out, 3)).G("status", "readyReplicas").Num()
			there := some(items(parseJSON(res(out, 4))), ready) && readyReplicas > 0
			return map[string]bool{
				"blocked": len(onDB) > 0 && there && failed(res(out, 2)),
				"allowed": succeeded(res(out, 1)),
				"port":    len(rules) > 0 && every(rules, only5432),
				"others": len(egress) == 0 && !some(ingress, func(p V) bool {
					for _, l := range labels {
						if selects(p.G("spec", "podSelector"), l) {
							return true
						}
					}
					return false
				}),
			}
		},
	},

	"init-page": {
		Commands: [][]string{get("gallery", "deploy", "gallery"), {"exec", "-n", "gallery", "deploy/gallery", "-c", "web", "--", "curl", "-s", "-m", "3", "http://localhost"}},
		Check: func(out []Result, _ Files) map[string]bool {
			d := parseJSON(res(out, 0))
			pod := d.G("spec", "template", "spec")
			inits := filter(pod.G("initContainers").Arr(), func(c V) bool { return image(c.G("image")) == "busybox:1.37" })
			shared := pluck(filter(pod.G("volumes").Arr(), func(v V) bool { return v.G("emptyDir").Truthy() }), "name")
			html := pluck(filter(named(d, "web").G("volumeMounts").Arr(), func(m V) bool {
				return stripSlash(m.G("mountPath")) == "/usr/share/nginx/html" && includesV(shared, m.G("name"))
			}), "name")
			page := res(out, 1)
			return map[string]bool{
				"init": len(inits) > 0,
				"volume": some(inits, func(c V) bool {
					return some(c.G("volumeMounts").Arr(), func(m V) bool { return includesV(html, m.G("name")) })
				}),
				"page": rolledOut(d, 2) && succeeded(page) && strings.Contains(page.Stdout, "Summer exhibition"),
			}
		},
	},

	"wiki-storage": {
		Commands: [][]string{get("wiki", "pvc", "pages"), get("wiki", "deploy", "wiki")},
		Check: func(out []Result, _ Files) map[string]bool {
			pvc := parseJSON(res(out, 0))
			d := parseJSON(res(out, 1))
			volumes := pluck(filter(d.G("spec", "template", "spec", "volumes").Arr(), func(v V) bool {
				return v.G("persistentVolumeClaim", "claimName").Is("pages")
			}), "name")
			mount := some(named(d, "wiki").G("volumeMounts").Arr(), func(m V) bool {
				return stripSlash(m.G("mountPath")) == "/data" && includesV(volumes, m.G("name"))
			})
			return map[string]bool{
				"claim":   mebibytes(pvc.G("spec", "resources", "requests", "storage")) == 2048 && joinJS(pvc.G("spec", "accessModes").Arr(), ",") == "ReadWriteOnce",
				"mount":   mount,
				"running": mount && pvc.G("status", "phase").Is("Bound") && rolledOut(d, 1),
			}
		},
	},

	"safe-update": {
		Commands: [][]string{get("search", "deploy", "search")},
		Check: func(out []Result, _ Files) map[string]bool {
			d := parseJSON(res(out, 0))
			rolling := d.G("spec", "strategy", "type").Is("RollingUpdate") && d.G("spec", "replicas").IsNum(4)
			u := d.G("spec", "strategy", "rollingUpdate")
			surge := podCount(u.G("maxSurge"), 4, math.Ceil)
			return map[string]bool{
				"available": rolling && podCount(u.G("maxUnavailable"), 4, math.Floor) == 0,
				"surge":     rolling && surge >= 1 && surge <= 2,
				"version":   image(named(d, "search").G("image")) == "nginx:1.28" && rolledOut(d, 4),
			}
		},
	},

	"roll-back": {
		Commands: [][]string{get("login", "deploy", "login")},
		Check: func(out []Result, _ Files) map[string]bool {
			d := parseJSON(res(out, 0))
			version := image(named(d, "login").G("image")) == "nginx:1.27"
			return map[string]bool{"version": version, "running": version && rolledOut(d, 3)}
		},
	},

	"ready-check": {
		Commands: [][]string{get("catalog", "deploy", "catalog")},
		Check: func(out []Result, _ Files) map[string]bool {
			d := parseJSON(res(out, 0))
			c := named(d, "web")
			ports := pluck(filter(c.G("ports").Arr(), func(p V) bool { return p.G("containerPort").IsNum(8080) }), "name")
			asks := func(p V) bool {
				get := p.G("httpGet")
				return get.G("path").Is("/ready") && (numberJS(get.G("port")) == 8080 || includesV(ports, get.G("port"))) && get.G("scheme").Or(of("HTTP")).Is("HTTP")
			}
			s := c.G("startupProbe")
			window := numberJS(s.G("periodSeconds").Or(of(10.0)))*numberJS(s.G("failureThreshold").Or(of(3.0))) + numberJS(s.G("initialDelaySeconds").Or(of(0.0)))
			return map[string]bool{
				"readiness": asks(c.G("readinessProbe")),
				"startup":   asks(s) && window == 60,
				"running":   rolledOut(d, 2),
			}
		},
	},

	"last-words": {
		Reads: []string{"error.txt"},
		Check: func(_ []Result, files Files) map[string]bool {
			text := files["error.txt"]
			return map[string]bool{"found": strings.Contains(text, importError), "only": trimJS(text) == importError}
		},
	},

	"old-manifest": {
		Commands: [][]string{get("archive", "ingress", "archive")},
		Reads:    []string{"archive.yaml"},
		Check: func(out []Result, files Files) map[string]bool {
			text := files["archive.yaml"]
			return map[string]bool{
				"applied": target(parseJSON(res(out, 0)), "archive.example.com", "/") == "archive:80",
				"file":    mlTest(ingressV1, text) && !strings.Contains(text, "v1beta1"),
			}
		},
	},

	"db-password": {
		Commands: [][]string{get("warehouse", "secret", "db"), get("warehouse", "deploy", "warehouse"), {"exec", "-n", "warehouse", "deploy/warehouse", "--", "printenv", "DB_PASSWORD"}},
		Check: func(out []Result, _ Files) map[string]bool {
			d := parseJSON(res(out, 1))
			var ref V
			for _, e := range named(d, "app").G("env").Arr() {
				if e.G("name").Is("DB_PASSWORD") {
					ref = e.G("valueFrom", "secretKeyRef")
					break
				}
			}
			env := res(out, 2)
			return map[string]bool{
				"secret":    parseJSON(res(out, 0)).G("data", "password").Is("cHJhY3RpY2Utb25seQ=="), // btoa("practice-only")
				"reference": ref.G("name").Is("db") && ref.G("key").Is("password"),
				"plain":     !d.Undef() && !strings.Contains(d.G("spec", "template").Stringify(), "practice-only"),
				"running":   rolledOut(d, 2) && succeeded(env) && trimJS(env.Stdout) == "practice-only",
			}
		},
	},

	"read-only": {
		Commands: [][]string{{"auth", "can-i", "--list", "-n", "status", display}, {"auth", "can-i", "--list", "-n", "default", display}, get("status", "serviceaccount", "display")},
		Check: func(out []Result, _ Files) map[string]bool {
			there := !parseJSON(res(out, 2)).Undef()
			here := rights(res(out, 0))
			may := func(resource, verb string) bool {
				if !there {
					return false
				}
				for _, x := range here {
					if x.resource == resource && !x.limited && (contains(x.verbs, verb) || contains(x.verbs, "*")) {
						return true
					}
				}
				return false
			}
			harmless := true
			for _, x := range here {
				if !contains([]string{"pods", "pods/log"}, x.resource) {
					harmless = false
				}
				for _, v := range x.verbs {
					if !contains([]string{"get", "list", "watch"}, v) {
						harmless = false
					}
				}
			}
			pods := may("pods", "get") && may("pods", "list")
			return map[string]bool{
				"limited": pods && harmless && succeeded(res(out, 1)) && len(rights(res(out, 1))) == 0,
				"pods":    pods,
				"logs":    may("pods/log", "get"),
			}
		},
	},

	"quota-blocked": {
		Commands: [][]string{get("lab", "deploy", "calc"), get("lab", "resourcequota")},
		Check: func(out []Result, _ Files) map[string]bool {
			d := parseJSON(res(out, 0))
			list := items(parseJSON(res(out, 1)))
			var hard V
			if len(list) > 0 {
				hard = list[0].G("spec", "hard")
			}
			cs := containersOf(d)
			return map[string]bool{
				"resources": len(cs) > 0 && every(cs, func(c V) bool {
					r := c.G("resources")
					return r.G("limits", "memory").Truthy() && r.G("requests", "cpu").Or(r.G("limits", "cpu")).Truthy()
				}),
				"running": rolledOut(d, 2),
				"quota": len(list) == 1 && len(hard.Obj()) == 3 && hard.G("requests.cpu").Is("500m") &&
					hard.G("requests.memory").Is("512Mi") && hard.G("limits.memory").Is("1Gi"),
			}
		},
	},

	"silent-service": {
		Commands: [][]string{get("booking", "service", "booking"), get("booking", "pods"), get("booking", "deploy", "booking"), {"exec", "-n", "booking", "deploy/client", "--", "wget", "-qO-", "-T", "2", "http://booking"}},
		Check: func(out []Result, _ Files) map[string]bool {
			selector := parseJSON(res(out, 0)).G("spec", "selector")
			var behind []V
			if selector.Truthy() {
				behind = filter(items(parseJSON(res(out, 1))), func(p V) bool { return ready(p) && matches(selector, p.G("metadata", "labels")) })
			}
			d := parseJSON(res(out, 2))
			c := containersOf(d)
			page := res(out, 3)
			return map[string]bool{
				"endpoints": len(behind) == 2 && every(behind, func(p V) bool { return p.G("metadata", "labels", "app").Is("booking") }),
				"answer":    succeeded(page) && strings.Contains(page.Stdout, "nginx"),
				"deployment": rolledOut(d, 2) && sortedEntries(d.G("spec", "template", "metadata", "labels")) == `[["app","booking"],["tier","web"]]` &&
					len(c) == 1 && image(c[0].G("image")) == "nginxinc/nginx-unprivileged:1.28" && c[0].G("ports").LenIs(1) && c[0].G("ports").I(0).G("containerPort").IsNum(8080),
			}
		},
	},

	"ingress-rules": {
		Commands: [][]string{visit("/api", "store.example.com"), visit("/", "docs.example.com"), visit("/", "store.example.com")},
		Check: func(out []Result, _ Files) map[string]bool {
			return map[string]bool{
				// with a rewrite to / the Service answers with its start page
				"api":  says(res(out, 0), "[]") || says(res(out, 0), "api"),
				"docs": says(res(out, 1), "<h1>Docs</h1>"),
				"web":  says(res(out, 2), "<h1>Store</h1>"),
			}
		},
	},
}

// sortedEntries is JSON.stringify(Object.entries(o).sort()).
func sortedEntries(o V) string {
	m := o.Obj()
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([]any, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, []any{k, m[k].v})
	}
	return of(pairs).Stringify()
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
