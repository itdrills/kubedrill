//go:build ignore

// gen bundles the upstream RBAC bootstrap policy into rbac.json.gz.
// Usage: go run gen.go OUTPUT FILE.yaml... (see scripts/update-openapi.sh)
package main

import (
	"compress/gzip"
	"encoding/json"
	"log"
	"os"

	"sigs.k8s.io/yaml"
)

func main() {
	var items []map[string]any
	for _, f := range os.Args[2:] {
		b, err := os.ReadFile(f)
		if err != nil {
			log.Fatal(err)
		}
		var list struct{ Items []map[string]any }
		if err := yaml.Unmarshal(b, &list); err != nil {
			log.Fatal(err)
		}
		items = append(items, list.Items...)
	}
	// kubeadm adds this binding for the group of the admin kubeconfig.
	items = append(items, map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRoleBinding", "metadata": map[string]any{"name": "kubeadm:cluster-admins"},
		"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "cluster-admin"},
		"subjects": []any{map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Group", "name": "kubeadm:cluster-admins"}},
	})
	out, err := os.Create(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	zw, _ := gzip.NewWriterLevel(out, gzip.BestCompression)
	if err := json.NewEncoder(zw).Encode(items); err != nil {
		log.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		log.Fatal(err)
	}
	if err := out.Close(); err != nil {
		log.Fatal(err)
	}
}
