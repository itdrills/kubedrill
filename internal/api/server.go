// Package api exposes the simulated cluster through a Kubernetes-compatible
// HTTP API: legacy discovery, OpenAPI v3 (for kubectl explain/validation),
// CRUD, patch (JSON, merge, strategic, simplified server-side apply), watch,
// Table output for kubectl get, logs and the scale subresource.
package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/itdrills/kubedrill/internal/brand"
	"github.com/itdrills/kubedrill/internal/registry"
	"github.com/itdrills/kubedrill/internal/sim"
)

// maxBody limits request bodies (manifests) to 4 MiB.
const maxBody = 4 << 20

// Server is the HTTP front-end of a simulated cluster.
type Server struct {
	Cluster *sim.Cluster
	// Token is required as bearer token on every API request (except health).
	Token string
	// Admin handles the simulator's own API below brand.AdminPathPrefix.
	Admin http.Handler
	// Logf receives request logs; nil disables logging.
	Logf func(format string, args ...any)

	once sync.Once
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/healthz", "/livez", "/readyz":
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "ok")
		return
	}
	s.once.Do(func() { s.Cluster.SetAPI(s.call) })
	user, err := s.authenticate(r)
	if err == nil {
		user, err = s.impersonate(r, user)
	}
	if err != nil {
		writeStatus(w, err)
		return
	}
	if s.Logf != nil {
		s.Logf("%s %s", r.Method, r.URL.RequestURI())
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	p := r.URL.Path
	if strings.HasPrefix(p, brand.AdminPathPrefix) && !superuser(user) {
		writeStatus(w, forbidden(user, sim.Attributes{Verb: strings.ToLower(r.Method), Path: p}))
		return
	}
	switch {
	case strings.HasPrefix(p, brand.AdminPathPrefix+"/") || p == brand.AdminPathPrefix:
		if s.Admin == nil {
			http.NotFound(w, r)
			return
		}
		s.Admin.ServeHTTP(w, r)
	case !isResourcePath(p):
		if err := s.authorize(user, sim.Attributes{Verb: strings.ToLower(r.Method), Path: p}); err != nil {
			writeStatus(w, err)
			return
		}
		s.serveMeta(w, r)
	case strings.HasPrefix(p, "/api/"):
		s.serveResource(w, r, schema.GroupVersion{Version: "v1"}, strings.TrimPrefix(p, "/api/v1"), user)
	default:
		parts := strings.SplitN(strings.TrimPrefix(p, "/apis/"), "/", 3)
		s.serveResource(w, r, schema.GroupVersion{Group: parts[0], Version: parts[1]}, "/"+parts[2], user)
	}
}

// isResourcePath tells requests for objects from discovery and other
// non-resource requests.
func isResourcePath(p string) bool {
	segs := strings.Split(strings.Trim(p, "/"), "/")
	return segs[0] == "api" && len(segs) > 2 && segs[1] == "v1" || segs[0] == "apis" && len(segs) > 3
}

// serveMeta answers version, discovery and OpenAPI requests.
func (s *Server) serveMeta(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case p == "/version" || p == "/version/":
		writeJSON(w, http.StatusOK, versionInfo())
	case p == "/api" || p == "/api/":
		s.serveAPIVersions(w, r)
	case p == "/apis" || p == "/apis/":
		writeJSON(w, http.StatusOK, s.apiGroupList())
	case strings.HasPrefix(p, "/openapi/v3"):
		s.serveOpenAPIV3(w, r)
	case p == "/openapi/v2":
		serveOpenAPIV2(w)
	case p == "/api/v1" || p == "/api/v1/":
		writeJSON(w, http.StatusOK, s.resourceList(schema.GroupVersion{Version: "v1"}))
	case strings.HasPrefix(p, "/apis/"):
		group, version, _ := strings.Cut(strings.Trim(strings.TrimPrefix(p, "/apis/"), "/"), "/")
		if version == "" {
			s.serveGroup(w, group)
			return
		}
		gv := schema.GroupVersion{Group: group, Version: version}
		if len(registry.ForGroupVersion(s.Cluster.Resources(), gv)) == 0 {
			writeStatus(w, notFoundPath())
			return
		}
		writeJSON(w, http.StatusOK, s.resourceList(gv))
	default:
		writeStatus(w, notFoundPath())
	}
}

func notFoundPath() error {
	return &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: http.StatusNotFound,
		Reason: metav1.StatusReasonNotFound, Message: "the server could not find the requested resource",
		Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Type: metav1.CauseTypeUnexpectedServerResponse, Message: "404 page not found"}}}}}
}

// writeJSON writes v as JSON.
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache, private")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	_ = enc.Encode(v)
}

// writeStatus converts an error into a metav1.Status response.
func writeStatus(w http.ResponseWriter, err error) {
	var st metav1.Status
	if se, ok := err.(apierrors.APIStatus); ok {
		st = se.Status()
	} else {
		st = apierrors.NewInternalError(err).Status()
	}
	st.Kind = "Status"
	st.APIVersion = "v1"
	if st.Status == "" {
		st.Status = metav1.StatusFailure
	}
	code := int(st.Code)
	if code == 0 {
		code = http.StatusInternalServerError
	}
	writeJSON(w, code, st)
}

// encodeObject returns a JSON-ready copy of a stored object in the requested
// version with apiVersion/kind set.
func encodeObject(res *registry.Resource, obj runtime.Object) runtime.Object {
	if res.FromStorage != nil {
		obj = res.FromStorage(obj)
	}
	o := obj.DeepCopyObject()
	o.GetObjectKind().SetGroupVersionKind(res.GVK())
	return o
}

func versionInfo() map[string]string {
	return map[string]string{
		"major": "1", "minor": strings.Split(strings.TrimPrefix(sim.KubernetesVersion, "v"), ".")[1],
		"gitVersion":   sim.KubernetesVersion + "+" + brand.Binary,
		"gitCommit":    "0000000000000000000000000000000000000000",
		"gitTreeState": "clean", "buildDate": "2026-01-01T00:00:00Z",
		"goVersion": "go1-simulated", "compiler": "gc", "platform": "linux/arm64",
		"emulationMajor": "1", "emulationMinor": strings.Split(strings.TrimPrefix(sim.KubernetesVersion, "v"), ".")[1],
	}
}

func (s *Server) serveAPIVersions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"kind": "APIVersions", "versions": []string{"v1"},
		"serverAddressByClientCIDRs": []map[string]string{{"clientCIDR": "0.0.0.0/0", "serverAddress": r.Host}},
	})
}

func (s *Server) apiGroupList() *metav1.APIGroupList {
	l := &metav1.APIGroupList{TypeMeta: metav1.TypeMeta{Kind: "APIGroupList", APIVersion: "v1"}}
	for _, gv := range registry.GroupVersions(s.Cluster.Resources()) {
		if gv.Group == "" {
			continue
		}
		v := metav1.GroupVersionForDiscovery{GroupVersion: gv.String(), Version: gv.Version}
		if n := len(l.Groups); n > 0 && l.Groups[n-1].Name == gv.Group {
			l.Groups[n-1].Versions = append(l.Groups[n-1].Versions, v)
			continue
		}
		l.Groups = append(l.Groups, metav1.APIGroup{Name: gv.Group, Versions: []metav1.GroupVersionForDiscovery{v}, PreferredVersion: v})
	}
	return l
}

func (s *Server) serveGroup(w http.ResponseWriter, group string) {
	for _, g := range s.apiGroupList().Groups {
		if g.Name == group {
			g.TypeMeta = metav1.TypeMeta{Kind: "APIGroup", APIVersion: "v1"}
			writeJSON(w, http.StatusOK, g)
			return
		}
	}
	writeStatus(w, notFoundPath())
}

func (s *Server) resourceList(gv schema.GroupVersion) *metav1.APIResourceList {
	l := &metav1.APIResourceList{TypeMeta: metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"}, GroupVersion: gv.String()}
	for _, r := range registry.ForGroupVersion(s.Cluster.Resources(), gv) {
		l.APIResources = append(l.APIResources, metav1.APIResource{
			Name: r.GVR.Resource, SingularName: r.Singular, Namespaced: r.Namespaced, Kind: r.Kind,
			Verbs: r.Verbs(), ShortNames: r.ShortNames, Categories: r.Categories,
			StorageVersionHash: storageHash(r.GVK().String()),
		})
		for _, sub := range r.Subresources {
			ar := metav1.APIResource{Name: r.GVR.Resource + "/" + sub, Namespaced: r.Namespaced, Kind: r.Kind, Verbs: []string{"get", "patch", "update"}}
			switch sub {
			case "log":
				ar.Verbs = []string{"get"}
				ar.Kind = "Pod"
			case "exec", "portforward", "attach":
				ar.Kind = map[string]string{"exec": "PodExecOptions", "portforward": "PodPortForwardOptions", "attach": "PodAttachOptions"}[sub]
				ar.Verbs = []string{"create", "get"}
			case "eviction":
				ar.Group, ar.Version, ar.Kind, ar.Verbs = "policy", "v1", "Eviction", []string{"create"}
			case "token":
				ar.Group, ar.Version, ar.Kind, ar.Verbs = "authentication.k8s.io", "v1", "TokenRequest", []string{"create"}
			case "finalize":
				ar.Verbs = []string{"update"}
			case "scale":
				ar.Group, ar.Version, ar.Kind = "autoscaling", "v1", "Scale"
			}
			l.APIResources = append(l.APIResources, ar)
		}
	}
	return l
}

func unsupportedMediaType(ct string, custom bool) error {
	types := "application/json-patch+json, application/merge-patch+json, application/apply-patch+yaml"
	if !custom {
		types += ", application/strategic-merge-patch+json"
	}
	return &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: http.StatusUnsupportedMediaType,
		Reason: metav1.StatusReasonUnsupportedMediaType, Message: fmt.Sprintf("the body of the request was in an unknown format - accepted media types include: %s (got %q)", types, ct)}}
}

func storageHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.StdEncoding.EncodeToString(sum[:8])
}
