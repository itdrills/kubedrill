# KubeDrill in the browser

`dist/kubedrill.wasm` contains the simulated cluster and the real, almost
unmodified kubectl v1.37. kubectl talks to the simulated API server inside the
module; nothing leaves the page. Every answer comes from kubectl and the
simulated API, no output is prepared per command. Which commands behave like on
a real cluster is listed in [kubectl-coverage.md](kubectl-coverage.md).

## Build

```sh
make wasm        # dist/: kubedrill.wasm (.gz, .br), wasm_exec.js, kubedrill.mjs, memfs.mjs, kubedrill.d.mts
make test-wasm   # builds and runs the tests under Node
```

`scripts/build-wasm.sh` copies `k8s.io/kubectl` and `github.com/moby/term` in the
versions of `go.mod`, applies `wasm/patches/*.patch` and builds with a separate
module file, so normal builds use the original modules. The patches replace what
does not exist in a browser: terminal sizes, `umask`, signals, `exec` of plugins
and of the editor. If a patch does not apply after an update of kubectl, the
script stops with an error. Then copy the new module, make the same changes and
write the result back as a patch:

```sh
M=$(go list -m -f '{{.Dir}}' k8s.io/kubectl)
cp -R "$M" /tmp/new && chmod -R u+w /tmp/new   # edit /tmp/new, then:
git diff --no-index "$M" /tmp/new > wasm/patches/kubectl.patch   # and shorten the paths to a/ and b/
```

`BROTLI_QUALITY=5` makes the build faster and the `.br` file larger. All files of
`dist/` belong together; `wasm_exec.js` has to come from the Go version of the build.

Serve `kubedrill.wasm` as `application/wasm` and compressed. A strict
Content-Security-Policy needs `script-src 'wasm-unsafe-eval'`. Loading the module
in a Web Worker keeps the page responsive while it starts.

## Interface

```js
import { KubeDrill, diffStates } from "./kubedrill.mjs";

const kd = await KubeDrill.start();          // loads the files next to kubedrill.mjs
await kd.seed(yaml);                         // starting state of the exercise
const start = await kd.snapshot();

const run = kd.run(["scale", "deploy", "api", "--replicas=3"]);
const { code, stdout, stderr, reads, writes } = await run;

await kd.advance("60s");                     // let the controllers finish
const mine = await kd.state();
const { state } = await kd.stateAfter(start, [["scale", "deployment/api", "--replicas", "3"]]);
const solved = diffStates(mine, state).length === 0;
```

The types are in [web/kubedrill.d.mts](../web/kubedrill.d.mts).

| Call | Meaning |
|---|---|
| `KubeDrill.start({wasm, wasmExec, speed, random, env})` | Starts a healthy, 12 days old cluster with one control plane node and two workers. `wasm`: URL, Response, bytes or compiled module. `speed`: simulated seconds per second (5). `random`: seed of generated names; the same seed and commands give the same names. |
| `run(args, stdin?, options?)` | Runs kubectl; `args` without `kubectl`, already split (there is no shell: no pipes, no redirection). Returns a promise with `code`, `stdout`, `stderr`, `reads`, `writes`, and a method `cancel()` (Ctrl+C, code 130). Options: `onStdout(text)`, `onStderr(text)`, `onAccess(access)` while it runs, `editor({path, text})` for `kubectl edit`. |
| `seed(yaml, options?)` | Replaces the cluster, see below. Rejects with the API server's message if an object is invalid. |
| `snapshot()`, `restore(s)` | Cluster, simulated time and files below `/home/user` and `/tmp`. Snapshots can be stored with `structuredClone` or IndexedDB. Commands must not be running. |
| `state({all?})` | Comparable state, see below. |
| `stateAfter(snapshot, commands, {settle?})` | Runs commands from a snapshot, lets `settle` (60s) pass, returns `{state, results}` and puts the current cluster back. |
| `advance(time)` | Simulated time passes at once: `"90s"`, `"2h"`, `"1d"` or seconds. |
| `diffStates(a, b)` | List of `{path, a, b}`; empty if equal. |
| `fs` | The files kubectl sees (`writeFile`, `readText`, `list`, `remove`, `chdir`, …). The kubeconfig is `/home/user/.kube/config`, the working directory `/home/user`. |

Several commands may run at the same time, for example `get pods -w` in a second
terminal.

### What a command looked at

`reads` holds the `get`, `list` and `watch` requests, `writes` all others, in the
order kubectl sent them:

```json
{"verb": "list", "resource": "pods", "namespace": "shop", "labelSelector": "app=api"}
{"verb": "get", "resource": "pods", "subresource": "log", "namespace": "shop", "name": "web", "query": {"previous": ["true"]}}
```

An exercise that only asks for information is solved if the command read the right
objects. `exec` and access reviews (`auth can-i`) count as `create`, so they are in
`writes`. A request that RBAC rejects is not recorded. How the answer was printed
(`-o wide`, jsonpath) is not visible in the requests; compare `stdout` for that.
Some commands send additional requests, for example `describe` lists events.

### Starting state

`seed()` takes several YAML documents. Missing namespaces are created. Two
annotations control the history; they are removed from the objects:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  namespace: shop
  annotations:
    kubedrill.itdrills.github.io/age: 3d
    kubedrill.itdrills.github.io/pod-names: api-7c9d8b6f5-abcde, api-7c9d8b6f5-fghij
```

Objects are created at that time in the past and the controllers work until now, so
pods run (or crash) with a plausible age, restarts and events. Pods with
`spec.nodeName` stay on that node. `Node` documents replace the default nodes
(labels, taints, capacity, `InternalIP` and conditions are used). Options:
`clusterAge` ("12d"), `defaultAge` ("0s"), `nodes`, `bare` (no ingress controller).

### Comparable state

`state()` returns

- `objects` by `Kind.group/namespace/name`, without status, UID, resourceVersion,
  timestamps, managed fields and bookkeeping annotations. Generated names end with `*`.
  Values the cluster chose (cluster IP, node port, node of a pod, volume of a claim,
  replicas set by an autoscaler) are left out or `<auto>`, so a fixed node port
  differs from a random one.
- `removed`: deleted objects of the installation, for example the DaemonSet `kube-proxy`.
- `kubeconfig`: current context, contexts with namespace, names of clusters and users.

Objects of the installation and those made by controllers (the pods of a
Deployment) appear only if somebody changed them. Deleting a pod of a Deployment
therefore leaves no trace; judge such exercises by `writes`. The same holds for
`rollout undo` back to the same template and for objects that were created and
deleted again. Events are not part of the state. Files are not either; read
them through `fs`.

Different but equivalent manifests are not recognised: `--port=80` adds a port to the
container, and a Deployment with it differs from one without.

## Limits

- `port-forward` answers with a message that it needs a real cluster; kubectl plugins do not exist.
- Containers are simulated: `exec` knows a small shell and common tools, there is no
  Internet access, and `sleep` does not wait.
- Server-side apply knows no managed fields and reports no conflicts. Admission
  webhooks, ValidatingAdmissionPolicies and CEL rules of CRDs are stored, not evaluated.
- No preemption; the HorizontalPodAutoscaler supports resource metrics only; pods
  disappear at once when deleted; `pods/resize` is missing.
- Gateway API kinds exist only after their CRDs were applied, and nothing implements them.
- The admin of the kubeconfig keeps full access even if RBAC bindings are deleted.
- A crash inside the module ends it; `run()` then rejects with the message.

## Measurements

MacBook with Apple silicon, Node 26, `node web/test/bench.mjs`:

| | Spike (2026-12-17) | Now |
|---|---|---|
| raw | 127.0 MB | 135.0 MB |
| gzip -9 | 20.6 MB | 22.5 MB |
| brotli -q 11 | 12.3 MB | 13.6 MB |
| ready for the first command | 345 ms | 0.76 s (78 ms compiling, 0.68–0.72 s starting) |

The start now includes a seeded cluster with twelve days of history, which the spike
did not have. Commands take 15–120 ms, `restore` 10 ms, `advance("60s")` 0.3 s. The
module uses 130 MB of memory (spike: 144 MB); the Node process as a whole about
520 MB. Nothing has been measured in a browser or on a phone yet.
