//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// examSource writes a task package in the format of the ITDrills endpoint
// (made-up texts, a real task id) and returns its file:// URL.
func examSource(t *testing.T, dir, check string) string {
	t.Helper()
	world := `apiVersion: v1
kind: Namespace
metadata:
  name: login
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: login
  namespace: login
spec:
  replicas: 3
  selector:
    matchLabels: {app: login}
  template:
    metadata:
      labels: {app: login}
    spec:
      containers:
      - name: login
        image: nginx:1.27
`
	text := map[string]any{"de": []string{"Bringe login zurück auf nginx:1.27. Notiz nach ~/notes.txt."}, "en": []string{"Bring login back to nginx:1.27. Notes go to ~/notes.txt."}}
	pkg := map[string]any{
		"format": "kubedrill-exam/v1", "id": "ckad", "version": "e2e-" + check, "target": 66, "cluster_age": "41d", "world": world,
		"areas": []any{map[string]any{"id": "deployment", "weight": 100, "title": map[string]any{"de": "Ausrollen", "en": "Deployment"}}},
		"setup": []string{"kubectl set image deployment/login -n login login=nginx:1.28-slim-v2"},
		"files": map[string]string{"notes/readme.txt": "practice\n"},
		"tasks": []any{map[string]any{
			"id": "roll-back", "area": "deployment", "minutes": 7, "namespace": "login", "chapter": "tag05",
			"title": map[string]any{"de": "Zurückrollen", "en": "Roll back"}, "text": text,
			"hints": map[string]any{"de": []string{"rollout history"}, "en": []string{"rollout history"}},
			"checks": []any{
				map[string]any{"id": check, "points": 2, "keep": false, "de": "Version", "en": "Version"},
				map[string]any{"id": "running", "points": 1, "keep": false, "de": "Läuft", "en": "Running"},
			},
			"solution": map[string]any{"files": map[string]string{}, "run": []string{"kubectl rollout undo deployment/login -n login --to-revision=1"}},
		}},
	}
	write := func(name string, v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("exams/ckad.json", pkg)
	write("exams.json", map[string]any{"format": "kubedrill-exams/v1", "exams": []any{
		map[string]any{"id": "ckad", "version": "e2e-" + check, "title": map[string]any{"de": "CKAD-Übung", "en": "CKAD practice"}},
	}})
	return "file://" + dir
}

func TestPracticeExam(t *testing.T) {
	e := setup(t)
	src := examSource(t, filepath.Join(e.dir, "source"), "version")
	e.sim("start", "--port", fmt.Sprint(e.port), "--time-scale", "4")
	mustContain(t, e.sim("exam", "list", "--source", src, "--lang", "en"), "ckad", "CKAD practice")

	out := e.sim("exam", "start", "ckad", "--source", src, "--lang", "en")
	mustContain(t, out, "1 tasks, 3 points, 00:07:00", "Target: 66 %")
	examDir := filepath.Join(e.dir, "home", "exam", "home")
	if b, err := os.ReadFile(filepath.Join(examDir, "notes", "readme.txt")); err != nil || string(b) != "practice\n" {
		t.Fatalf("exam file: %q %v", b, err)
	}
	mustContain(t, e.kubectl("get", "deploy", "login", "-n", "login"), "login")
	mustContain(t, e.sim("exam", "tasks", "--source", src, "--lang", "en"), "Roll back", "Time left: 00:0")
	// "~/" in the task text is the exam directory
	mustContain(t, e.sim("exam", "task", "1", "--source", src, "--lang", "de"), "Zurückrollen", examDir+"/notes.txt")
	mustContain(t, e.sim("exam", "task", "roll-back", "--hint", "--source", src, "--lang", "en"), "Hint 1/1", "rollout history")
	mustContain(t, e.sim("status"), "Practice exam:     CKAD")

	// a challenge cannot start during the round
	if out, err := e.run(e.bin, "challenge", "start", "image-pull-backoff"); err == nil {
		t.Fatalf("challenge started during an exam:\n%s", out)
	}

	// the candidate repairs it with the real kubectl
	mustContain(t, e.kubectl("rollout", "undo", "deployment/login", "-n", "login", "--to-revision=1"), "rolled back")
	out = e.sim("exam", "submit", "--source", src, "--lang", "en")
	mustContain(t, out, "1. Roll back – 3/3", "[x] Version (2)", "Total: 3/3 = 100 %", "with help (1 hint)", "Practice, not proof")
	// submitting again shows the same result
	mustContain(t, e.sim("exam", "submit", "--source", src, "--lang", "en"), "Total: 3/3 = 100 %")
	mustContain(t, e.sim("exam", "stop", "--lang", "en"), "restored")
	if out, err := e.run("kubectl", "--context", "kubedrill", "get", "ns", "login"); err == nil {
		t.Fatalf("exam namespace still there after stop:\n%s", out)
	}

	// nothing done: no points
	e.sim("exam", "start", "ckad", "--source", src)
	mustContain(t, e.sim("exam", "submit", "--source", src, "--lang", "de"), "Gesamt: 0/3 = 0 %", "Übung, kein Nachweis")
	e.sim("exam", "stop")

	// a package with a check point this version does not know is not graded
	newer := examSource(t, filepath.Join(e.dir, "newer"), "brand-new-check")
	out, err := e.run(e.bin, "exam", "start", "ckad", "--source", newer, "--lang", "en")
	if err == nil || !strings.Contains(out, "brew upgrade kubedrill") || !strings.Contains(out, "roll-back/brand-new-check") {
		t.Fatalf("expected an update message, got %v:\n%s", err, out)
	}
	if e.prodHits.Load() != 0 {
		t.Fatalf("the production cluster was contacted %d times", e.prodHits.Load())
	}
}
