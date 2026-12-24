# Turns recorded cases into compact, gzip-compressed fixtures (see README.md).
import gzip, json, sys
# Files each grader reads (Grader.Reads in internal/exam); everything else is left out.
READS = {"last-words": {"error.txt"}, "old-manifest": {"archive.yaml"}, "out-of-memory": {"grund.txt"},
         "top-memory": {"top-pod.txt"}, "control-plane": {"service-cidr.txt", "etcd-daten.txt"},
         "kustomize-prod": {"shop/base/deployment.yaml", "shop/overlays/prod/kustomization.yaml"}}
src, dst = sys.argv[1], sys.argv[2]
d = json.load(open(src))
cases = []
for c in d["cases"]:
    cases.append({"name": c["name"], "task": c["task"], "results": c["results"],
                  "files": {k: v for k, v in c["files"].items() if k in READS.get(c["task"], set())},
                  "expected": c["check"]})
out = {"format": "kubedrill-exam-fixtures/v1", "exam": d["exam"],
       "source": "recorded from the TypeScript graders (grade.ts / grade-cka.ts) on the KubeDrill WebAssembly module",
       "cases": cases}
data = json.dumps(out, separators=(",", ":"), ensure_ascii=False, sort_keys=False).encode()
with open(dst, "wb") as f:
    with gzip.GzipFile(fileobj=f, mode="wb", mtime=0, filename="") as g:
        g.write(data)
print(dst, len(cases), len(data))
