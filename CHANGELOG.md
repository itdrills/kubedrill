# Changelog

## v0.3.0 – 2026-12-26

### New

- **Practice exams in the terminal: `kubedrill exam`.** Timed CKAD and CKA rounds with the
  tasks of the ITDrills practice exam: `exam list`, `start`, `tasks`, `task <n> [--hint]`,
  `status`, `submit`, `stop`. The task package is downloaded from itdrills.de, strictly
  validated and cached, so a round also starts offline; the CLI ships no task texts.
  Grading is local and by rules, the result is never uploaded (practice, not proof). The
  graders are ported from the website; shared fixtures (`internal/exam/testdata/fixtures`)
  make sure that both decide every check point the same. See [docs/exams.md](docs/exams.md).

## v0.2.0 – 2026-12-17

### New

- **KubeDrill in the browser.** The simulated cluster and the real kubectl v1.37 run
  as one WebAssembly module, without a server: run commands, seed a starting
  state, take snapshots, compare cluster states. The module is attached to the
  release as `kubedrill_0.2.0_web.tar.gz`, see [docs/browser.md](docs/browser.md).
- **Many more resources**: StatefulSet, DaemonSet, Job, CronJob, ReplicationController,
  PersistentVolume, PersistentVolumeClaim, StorageClass, NetworkPolicy,
  HorizontalPodAutoscaler, PodDisruptionBudget, ResourceQuota, LimitRange,
  PriorityClass, CertificateSigningRequest, CustomResourceDefinition with custom
  resources, and others.
- **`exec`, `attach`, `cp`, `debug` and `run -it`** work in a small simulated
  container. `wget`, `curl`, `nslookup` and `nc` reach simulated Services, DNS and
  Ingress; NetworkPolicies are enforced.
- **RBAC is enforced** for every user except the admin of the kubeconfig: `auth can-i`,
  `auth whoami`, `create token`, client certificates.
- `kubectl top`, `drain`, `cordon` and `taint`; more scheduler rules, init containers.
- A list of 484 kubectl commands is checked against the simulator with every test run:
  [docs/kubectl-coverage.md](docs/kubectl-coverage.md).

### Fixed

- Pods rejected by a quota are retried with a growing pause, at once after a change of the quota
  or the workload. Before, every second added an event.
- Automatic cluster IPs skip addresses that are in use; a Service could get the one of `kube-dns`.
- Output that a container writes after a `sleep` appears in the log at that time, not at the start.
- Containers that end by themselves restart while a starting state is built, so restart counts
  match the age of the pod.
- Browser: `describe` and `events` show the age of events in simulated time.
- Manifests with a removed API version get the real message of kubectl, and `kind: List` can be applied.

### Upgrading from v0.1.0

- The saved cluster in `~/.kubedrill/state.json` is kept. Objects that belong to a new
  installation, for example the DaemonSet `kube-proxy` and the default roles, are added
  on the first start.
- `kubedrill reset` gives you a fresh cluster.

### Not available

`port-forward`, admission webhooks, CEL rules and `pods/resize`. All limits are listed
in the [README](README.md#limits-of-the-simulation).

## v0.1.0 – 2026-11-23

First release: local API server for the real kubectl, Deployments, Services, Ingress,
image check against the registry, and seven challenges with hints.
