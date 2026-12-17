#!/usr/bin/env bash
# Refreshes the embedded upstream Kubernetes OpenAPI v3 documents and the
# RBAC bootstrap policy.
set -euo pipefail
cd "$(dirname "$0")/.."
K8S_VERSION="${1:?kubernetes version like v1.37.2 required}"
BASE="https://raw.githubusercontent.com/kubernetes/kubernetes/${K8S_VERSION}"
for f in api__v1 apis__admissionregistration.k8s.io__v1 apis__apiextensions.k8s.io__v1 apis__apps__v1 \
  apis__authentication.k8s.io__v1 apis__authorization.k8s.io__v1 apis__autoscaling__v1 apis__autoscaling__v2 \
  apis__batch__v1 apis__certificates.k8s.io__v1 apis__coordination.k8s.io__v1 apis__discovery.k8s.io__v1 \
  apis__networking.k8s.io__v1 apis__node.k8s.io__v1 apis__policy__v1 apis__rbac.authorization.k8s.io__v1 \
  apis__scheduling.k8s.io__v1 apis__storage.k8s.io__v1; do
  curl -fsSL "${BASE}/api/openapi-spec/v3/${f}_openapi.json" | gzip -9n > "internal/api/openapi/${f}.json.gz"
  echo "updated internal/api/openapi/${f}.json.gz"
done
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
files=()
for f in cluster-roles cluster-role-bindings namespace-roles namespace-role-bindings; do
  curl -fsSL -o "$TMP/$f.yaml" "${BASE}/plugin/pkg/auth/authorizer/rbac/bootstrappolicy/testdata/$f.yaml"
  files+=("$TMP/$f.yaml")
done
go run internal/sim/defaults/gen.go internal/sim/defaults/rbac.json.gz "${files[@]}"
echo "updated internal/sim/defaults/rbac.json.gz"
