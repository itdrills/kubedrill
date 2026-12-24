package exam

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type fakeServer struct {
	*httptest.Server
	index, pkg []byte
	hits       atomic.Int64
	down       atomic.Bool
	agent      atomic.Value
}

func newFakeServer(t *testing.T, version string) *fakeServer {
	t.Helper()
	p := samplePackage()
	p["version"] = version
	f := &fakeServer{pkg: encode(t, p)}
	f.index = encode(t, map[string]any{"format": IndexFormat, "exams": []any{
		map[string]any{"id": "ckad", "version": version, "title": map[string]any{"de": "CKAD-Übung", "en": "CKAD practice"}},
	}})
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		f.agent.Store(r.Header.Get("User-Agent"))
		if f.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/kubedrill/exams.json":
			_, _ = w.Write(f.index)
		case "/kubedrill/exams/ckad.json":
			_, _ = w.Write(f.pkg)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func TestSourceDownloadsCachesAndWorksOffline(t *testing.T) {
	f := newFakeServer(t, "v1")
	cache := t.TempDir()
	src, err := NewSource(f.URL+"/kubedrill", cache, "kubedrill/test")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	e, offline, err := src.Package(ctx, "ckad")
	if err != nil || offline != nil || e.Version != "v1" {
		t.Fatalf("first download: %v %v %+v", err, offline, e)
	}
	if f.agent.Load() != "kubedrill/test" {
		t.Errorf("user agent %v", f.agent.Load())
	}
	// same version: only the index is downloaded again
	before := f.hits.Load()
	if _, _, err := src.Package(ctx, "ckad"); err != nil {
		t.Fatal(err)
	}
	if n := f.hits.Load() - before; n != 1 {
		t.Errorf("%d requests for an unchanged package, want 1 (index)", n)
	}
	// offline: the cached copy
	f.down.Store(true)
	e, offline, err = src.Package(ctx, "ckad")
	if err != nil || offline == nil || e.Version != "v1" {
		t.Fatalf("offline: %v %v", err, offline)
	}
	ix, offline, err := src.Index(ctx)
	if err != nil || offline == nil || len(ix.Exams) != 1 {
		t.Fatalf("offline index: %v %v", err, offline)
	}
	if c, err := src.Cached("ckad"); err != nil || c.Version != "v1" {
		t.Fatalf("cached: %v", err)
	}
}

func TestSourceNewVersionReplacesTheCache(t *testing.T) {
	f := newFakeServer(t, "v1")
	cache := t.TempDir()
	src, _ := NewSource(f.URL+"/kubedrill/", cache, "")
	if _, _, err := src.Package(context.Background(), "ckad"); err != nil {
		t.Fatal(err)
	}
	g := newFakeServer(t, "v2")
	src2, _ := NewSource(g.URL+"/kubedrill", cache, "")
	e, _, err := src2.Package(context.Background(), "ckad")
	if err != nil || e.Version != "v2" {
		t.Fatalf("new version: %v %+v", err, e)
	}
}

func TestSourceRejectsBadPackages(t *testing.T) {
	ctx := context.Background()
	t.Run("version differs from index", func(t *testing.T) {
		f := newFakeServer(t, "v1")
		p := samplePackage()
		p["version"] = "v0"
		f.pkg = encode(t, p)
		src, _ := NewSource(f.URL+"/kubedrill", t.TempDir(), "")
		if _, _, err := src.Package(ctx, "ckad"); err == nil || !strings.Contains(err.Error(), "version") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("unknown field is not cached", func(t *testing.T) {
		f := newFakeServer(t, "v1")
		p := samplePackage()
		p["version"] = "v1"
		p["surprise"] = true
		f.pkg = encode(t, p)
		cache := t.TempDir()
		src, _ := NewSource(f.URL+"/kubedrill", cache, "")
		if _, _, err := src.Package(ctx, "ckad"); err == nil {
			t.Fatal("accepted")
		}
		if _, err := os.Stat(filepath.Join(cache, "ckad.json")); err == nil {
			t.Fatal("an invalid package was cached")
		}
	})
	t.Run("too large", func(t *testing.T) {
		f := newFakeServer(t, "v1")
		f.pkg = make([]byte, MaxPackageBytes+10)
		src, _ := NewSource(f.URL+"/kubedrill", t.TempDir(), "")
		if _, _, err := src.Package(ctx, "ckad"); err == nil || !strings.Contains(err.Error(), "larger") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("unknown exam", func(t *testing.T) {
		f := newFakeServer(t, "v1")
		src, _ := NewSource(f.URL+"/kubedrill", t.TempDir(), "")
		if _, _, err := src.Package(ctx, "cks"); err == nil {
			t.Fatal("accepted")
		}
		if _, _, err := src.Package(ctx, "../etc"); err == nil {
			t.Fatal("accepted a path as id")
		}
	})
	t.Run("never downloaded and offline", func(t *testing.T) {
		f := newFakeServer(t, "v1")
		f.down.Store(true)
		src, _ := NewSource(f.URL+"/kubedrill", t.TempDir(), "")
		if _, _, err := src.Package(ctx, "ckad"); err == nil || !strings.Contains(err.Error(), "never downloaded") {
			t.Fatalf("got %v", err)
		}
	})
}

func TestSourceFromFiles(t *testing.T) {
	dir := t.TempDir()
	p := samplePackage()
	if err := os.MkdirAll(filepath.Join(dir, "exams"), 0o700); err != nil {
		t.Fatal(err)
	}
	ix, _ := json.Marshal(map[string]any{"format": IndexFormat, "exams": []any{map[string]any{"id": "ckad", "version": p["version"], "title": map[string]any{"de": "a", "en": "b"}}}})
	_ = os.WriteFile(filepath.Join(dir, "exams.json"), ix, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "exams", "ckad.json"), encode(t, p), 0o600)
	src, err := NewSource("file://"+dir, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if e, offline, err := src.Package(context.Background(), "ckad"); err != nil || offline != nil || e.ID != "ckad" {
		t.Fatalf("%v %v", err, offline)
	}
}

func TestNewSourceAcceptsOnlySafeSchemes(t *testing.T) {
	t.Setenv(SourceEnv, "")
	if s, err := NewSource("", t.TempDir(), ""); err != nil || s.Base != DefaultSource {
		t.Fatalf("default: %v %+v", err, s)
	}
	t.Setenv(SourceEnv, "https://mirror.example/kd")
	if s, _ := NewSource("", t.TempDir(), ""); s.Base != "https://mirror.example/kd" {
		t.Fatalf("env not used: %s", s.Base)
	}
	for _, bad := range []string{"http://itdrills.de/kubedrill", "ftp://x/y", "file://host/x", "javascript:alert(1)"} {
		if _, err := NewSource(bad, t.TempDir(), ""); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	for _, good := range []string{"http://127.0.0.1:8080/x", "http://localhost/x", "http://[::1]:9/x", "file:///tmp/x"} {
		if _, err := NewSource(good, t.TempDir(), ""); err != nil {
			t.Errorf("rejected %s: %v", good, err)
		}
	}
}
