package exam

import (
	"encoding/json"
	"strings"
	"testing"
)

// samplePackage is a small valid package with made-up texts; the real task
// texts are not part of this repository.
func samplePackage() map[string]any {
	task := func(id, area string, minutes int, checks ...map[string]any) map[string]any {
		return map[string]any{
			"id": id, "area": area, "minutes": minutes, "namespace": "ns-" + id, "chapter": "tag01",
			"title": map[string]any{"de": "Titel " + id, "en": "Title " + id},
			"text":  map[string]any{"de": []any{"Zeile"}, "en": []any{"Line"}},
			"hints": map[string]any{"de": []any{"Tipp"}, "en": []any{"Hint"}},
			"checks": func() []any {
				out := []any{}
				for _, c := range checks {
					out = append(out, c)
				}
				return out
			}(),
			"solution": map[string]any{"files": map[string]any{}, "run": []any{"kubectl get pods"}},
		}
	}
	check := func(id string, points int, keep bool) map[string]any {
		return map[string]any{"id": id, "points": points, "keep": keep, "de": "Prüfpunkt " + id, "en": "Check " + id}
	}
	return map[string]any{
		"format": PackageFormat, "id": "ckad", "version": "abc123", "target": 66, "cluster_age": "41d",
		"world": "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: ns-roll-back\n",
		"areas": []any{
			map[string]any{"id": "deployment", "weight": 60, "title": map[string]any{"de": "Ausrollen", "en": "Deployment"}},
			map[string]any{"id": "observability", "weight": 40, "title": map[string]any{"de": "Beobachten", "en": "Observability"}},
		},
		"setup": []any{"kubectl set image deployment/login -n login login=nginx:1.28-slim-v2"},
		"files": map[string]any{"archive.yaml": "apiVersion: v1\n", "shop/base/kustomization.yaml": "resources: []\n"},
		"tasks": []any{
			task("roll-back", "deployment", 4, check("version", 2, false), check("running", 1, false)),
			task("last-words", "observability", 6, check("found", 2, false), check("only", 1, true)),
		},
	}
}

func encode(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseValidPackage(t *testing.T) {
	e, err := Parse(encode(t, samplePackage()))
	if err != nil {
		t.Fatal(err)
	}
	if e.ID != "ckad" || len(e.Tasks) != 2 || e.Task("roll-back").Total() != 3 || e.Area("observability").Weight != 40 {
		t.Fatalf("unexpected package %+v", e)
	}
	if got := Unsupported(e); len(got) != 0 {
		t.Fatalf("all ids are known, got %v", got)
	}
}

func TestParseRejects(t *testing.T) {
	cases := map[string]func(p map[string]any){
		"unknown top-level field": func(p map[string]any) { p["extra"] = 1 },
		"unknown task field": func(p map[string]any) {
			p["tasks"].([]any)[0].(map[string]any)["surprise"] = true
		},
		"wrong format":      func(p map[string]any) { p["format"] = "kubedrill-exam/v2" },
		"weights not 100":   func(p map[string]any) { p["areas"].([]any)[0].(map[string]any)["weight"] = 50 },
		"bad cluster age":   func(p map[string]any) { p["cluster_age"] = "forty days" },
		"absolute file":     func(p map[string]any) { p["files"] = map[string]any{"/etc/passwd": "x"} },
		"parent dir":        func(p map[string]any) { p["files"] = map[string]any{"../x.yaml": "x"} },
		"nested parent dir": func(p map[string]any) { p["files"] = map[string]any{"a/../../x": "x"} },
		"hidden file":       func(p map[string]any) { p["files"] = map[string]any{".bashrc": "x"} },
		"home path":         func(p map[string]any) { p["files"] = map[string]any{"~/x": "x"} },
		"backslash":         func(p map[string]any) { p["files"] = map[string]any{`a\b`: "x"} },
		"file too large":    func(p map[string]any) { p["files"] = map[string]any{"big": strings.Repeat("x", MaxFileBytes+1)} },
		"unknown area":      func(p map[string]any) { p["tasks"].([]any)[0].(map[string]any)["area"] = "nope" },
		"duplicate task":    func(p map[string]any) { p["tasks"].([]any)[1].(map[string]any)["id"] = "roll-back" },
		"only keep checks": func(p map[string]any) {
			setChecks(p, 0, map[string]any{"id": "a", "points": 1, "keep": true, "de": "x", "en": "y"})
		},
		"zero points": func(p map[string]any) {
			setChecks(p, 0, map[string]any{"id": "a", "points": 0, "keep": false, "de": "x", "en": "y"})
		},
		"lines differ": func(p map[string]any) {
			p["tasks"].([]any)[0].(map[string]any)["text"] = map[string]any{"de": []any{"a", "b"}, "en": []any{"a"}}
		},
		"bad namespace":      func(p map[string]any) { p["tasks"].([]any)[0].(map[string]any)["namespace"] = "Not_OK" },
		"shell in setup":     func(p map[string]any) { p["setup"] = []any{"kubectl get pods; rm -rf ~"} },
		"pipe in setup":      func(p map[string]any) { p["setup"] = []any{"kubectl get pods | sh"} },
		"not kubectl":        func(p map[string]any) { p["setup"] = []any{"curl https://example.com"} },
		"file in setup":      func(p map[string]any) { p["setup"] = []any{"kubectl apply -f /etc/passwd"} },
		"kubeconfig":         func(p map[string]any) { p["setup"] = []any{"kubectl delete pod x --kubeconfig=/tmp/k"} },
		"other context":      func(p map[string]any) { p["setup"] = []any{"kubectl delete pod x --context prod"} },
		"from-file":          func(p map[string]any) { p["setup"] = []any{"kubectl create secret generic s --from-file=/etc/hosts"} },
		"exec in setup":      func(p map[string]any) { p["setup"] = []any{"kubectl exec deploy/x -- sh"} },
		"variable in setup":  func(p map[string]any) { p["setup"] = []any{`kubectl label ns a x="$HOME"`} },
		"unterminated quote": func(p map[string]any) { p["setup"] = []any{"kubectl label ns a 'x=y"} },
		"empty world":        func(p map[string]any) { p["world"] = " " },
		"area without task":  func(p map[string]any) { p["tasks"].([]any)[1].(map[string]any)["area"] = "deployment" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := samplePackage()
			mutate(p)
			if _, err := Parse(encode(t, p)); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	if _, err := Parse(append(encode(t, samplePackage()), []byte(`{}`)...)); err == nil {
		t.Fatal("trailing data accepted")
	}
	if _, err := Parse(make([]byte, MaxPackageBytes+1)); err == nil {
		t.Fatal("oversized package accepted")
	}
}

func setChecks(p map[string]any, task int, checks ...any) {
	p["tasks"].([]any)[task].(map[string]any)["checks"] = checks
}

func TestSetupArgs(t *testing.T) {
	got, err := SetupArgs(`kubectl create ingress a -n x --rule='a.example.com/*=svc:80' --class "nginx"`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"create", "ingress", "a", "-n", "x", "--rule=a.example.com/*=svc:80", "--class", "nginx"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q", got)
	}
}

func TestUnsupportedNamesUnknownIDs(t *testing.T) {
	p := samplePackage()
	setChecks(p, 0, map[string]any{"id": "brand-new", "points": 1, "keep": false, "de": "x", "en": "y"})
	p["tasks"].([]any)[1].(map[string]any)["id"] = "future-task"
	e, err := Parse(encode(t, p))
	if err != nil {
		t.Fatal(err)
	}
	got := Unsupported(e)
	if strings.Join(got, ",") != "roll-back/brand-new,future-task" {
		t.Fatalf("got %v", got)
	}
}

func TestParseIndex(t *testing.T) {
	ix, err := ParseIndex([]byte(`{"format":"kubedrill-exams/v1","exams":[{"id":"ckad","version":"v1","title":{"de":"CKAD","en":"CKAD"}}]}`))
	if err != nil || len(ix.Exams) != 1 {
		t.Fatal(ix, err)
	}
	for _, bad := range []string{
		`{"format":"kubedrill-exams/v2","exams":[]}`,
		`{"format":"kubedrill-exams/v1","exams":[],"x":1}`,
		`{"format":"kubedrill-exams/v1","exams":[{"id":"../x","version":"v1","title":{"de":"a","en":"b"}}]}`,
		`{"format":"kubedrill-exams/v1","exams":[{"id":"ckad","version":"v 1","title":{"de":"a","en":"b"}}]}`,
	} {
		if _, err := ParseIndex([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
