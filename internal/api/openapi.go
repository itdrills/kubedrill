package api

import (
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/itdrills/kubedrill/internal/sim"
)

// The OpenAPI v3 documents are the unmodified upstream Kubernetes specs
// (Apache-2.0, see internal/api/openapi/README.md). They enable
// `kubectl explain` and tell kubectl that the server performs field
// validation. The simulator itself implements only a subset of the
// operations described there.
//
//go:embed openapi/*.json.gz
var specFS embed.FS

// spec is a compressed document; it is unpacked when first requested.
type spec struct {
	raw  []byte
	hash string
	once sync.Once
	data []byte
}

func (s *spec) json() []byte {
	s.once.Do(func() {
		if s.raw == nil {
			return
		}
		if zr, err := gzip.NewReader(bytes.NewReader(s.raw)); err == nil {
			s.data, _ = io.ReadAll(zr)
		}
	})
	return s.data
}

func hashOf(b []byte) string {
	sum := sha512.Sum512(b)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// specs holds the embedded documents by path: "api/v1", "apis/apps/v1", ...
var specs = sync.OnceValue(func() map[string]*spec {
	out := map[string]*spec{}
	entries, _ := specFS.ReadDir("openapi")
	for _, e := range entries {
		raw, err := specFS.ReadFile("openapi/" + e.Name())
		if err != nil {
			continue
		}
		// api__v1.json.gz -> api/v1 ; apis__apps__v1.json.gz -> apis/apps/v1
		name := strings.ReplaceAll(strings.TrimSuffix(e.Name(), ".json.gz"), "__", "/")
		out[name] = &spec{raw: raw, hash: hashOf(raw)}
	}
	return out
})

// customSpecs builds documents for the custom resources of the cluster.
func (s *Server) customSpecs() map[string]*spec {
	docs := map[string]map[string]any{}
	paths := map[string]map[string]any{}
	for _, r := range s.Cluster.Resources() {
		if r.CRD == nil {
			continue
		}
		path := "apis/" + r.GVR.Group + "/" + r.GVR.Version
		if docs[path] == nil {
			docs[path] = map[string]any{}
			paths[path] = map[string]any{}
		}
		schema := map[string]any{"type": "object"}
		if js := sim.SchemaOf(r); js != nil {
			b, _ := json.Marshal(js)
			_ = json.Unmarshal(b, &schema)
		}
		props, _ := schema["properties"].(map[string]any)
		if props == nil {
			props = map[string]any{}
			schema["properties"] = props
		}
		props["apiVersion"] = map[string]any{"type": "string", "description": "APIVersion defines the versioned schema of this representation of an object."}
		props["kind"] = map[string]any{"type": "string", "description": "Kind is a string value representing the REST resource this object represents."}
		props["metadata"] = map[string]any{"type": "object", "description": "Standard object's metadata."}
		schema["x-kubernetes-group-version-kind"] = []any{map[string]any{"group": r.GVR.Group, "version": r.GVR.Version, "kind": r.Kind}}
		name := strings.Join([]string{r.GVR.Group, r.GVR.Version, r.Kind}, ".")
		docs[path][name] = schema
		// kubectl finds kinds and supported parameters through the paths.
		url := "/" + path + "/"
		if r.Namespaced {
			url += "namespaces/{namespace}/"
		}
		op := func(params ...any) map[string]any {
			return map[string]any{"x-kubernetes-group-version-kind": map[string]any{"group": r.GVR.Group, "version": r.GVR.Version, "kind": r.Kind}, "parameters": params,
				"responses": map[string]any{"200": map[string]any{"description": "OK"}}}
		}
		query := func(n string) any {
			return map[string]any{"name": n, "in": "query", "schema": map[string]any{"type": "string", "uniqueItems": true}}
		}
		paths[path][url+r.GVR.Resource+"/{name}"] = map[string]any{"get": op(), "patch": op(query("dryRun"), query("fieldManager"), query("fieldValidation"), query("force"))}
	}
	out := map[string]*spec{}
	for path, schemas := range docs {
		b, _ := json.Marshal(map[string]any{"openapi": "3.0.0", "info": map[string]any{"title": "Kubernetes CRD Swagger", "version": "v0.1.0"}, "paths": paths[path], "components": map[string]any{"schemas": schemas}})
		out[path] = &spec{data: b, hash: hashOf(b)}
	}
	return out
}

func (s *Server) serveOpenAPIV3(w http.ResponseWriter, r *http.Request) {
	p := strings.Trim(strings.TrimPrefix(r.URL.Path, "/openapi/v3"), "/")
	custom := s.customSpecs()
	if p == "" {
		paths := map[string]any{}
		for _, m := range []map[string]*spec{specs(), custom} {
			for name, s := range m {
				paths[name] = map[string]string{"serverRelativeURL": "/openapi/v3/" + name + "?hash=" + s.hash}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"paths": paths})
		return
	}
	doc, ok := custom[p]
	if !ok {
		doc, ok = specs()[p]
	}
	if !ok {
		writeStatus(w, notFoundPath())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Etag", `"`+doc.hash+`"`)
	if r.URL.Query().Get("hash") != "" {
		w.Header().Set("Cache-Control", "public, immutable")
		w.Header().Set("Expires", "Thu, 01 Jan 2099 00:00:00 GMT")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(doc.json())
}

// serveOpenAPIV2 answers with a document without types. kubectl asks for it
// when v3 does not know a type (a removed API version, or kind List) and then
// leaves the check to the server, as with a type missing in a real document.
func serveOpenAPIV2(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/com.github.proto-openapi.spec.v2.v1.0+protobuf")
	// openapi.v2.Document{Swagger: "2.0"}
	_, _ = w.Write([]byte("\x0a\x032.0"))
}
