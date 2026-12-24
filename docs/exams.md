# Practice exams

`kubedrill exam` runs timed practice rounds (CKAD, CKA) with the tasks of the
[ITDrills](https://itdrills.de) practice exam. This page describes the task package,
what KubeDrill accepts, how grading works and how the graders are kept in sync with
the website.

## Flow

1. `exam start <id>` downloads the index and, if its version changed, the package,
   validates it and caches it in `~/.kubedrill/exams/`. Without network the cached
   copy is used.
2. The simulator saves the current cluster, replaces it by the starting world of the
   package (`cluster_age` old), runs the setup commands (one simulated minute apart)
   and keeps the round (tasks, end time, hints) with the cluster state, so it
   survives `kubedrill stop`/`start`.
3. The files of the package are written to `~/.kubedrill/exam/home`. In task texts,
   `~/` means this directory; `exam task` shows the full path.
4. `exam submit` asks the simulator to let 40 s of simulated time pass, run the
   read-only kubectl commands of the graders (`get`, `exec`, `auth can-i`, `top`) and
   restore the cluster afterwards. The CLI then decides the check points, scores
   them and prints the result. Nothing leaves the computer.
5. `exam stop` restores the cluster from before the round (`--keep` keeps it).

## Package format

Index – `GET https://itdrills.de/kubedrill/exams.json`:

```json
{"format": "kubedrill-exams/v1",
 "exams": [{"id": "ckad", "version": "<hash>", "title": {"de": "…", "en": "…"}}]}
```

Package – `GET https://itdrills.de/kubedrill/exams/<id>.json`:

```json
{"format": "kubedrill-exam/v1", "id": "ckad", "version": "<hash>",
 "target": 66, "cluster_age": "41d", "world": "<multi-document YAML>",
 "areas": [{"id": "design", "weight": 20, "title": {"de": "…", "en": "…"}}],
 "setup": ["kubectl set image deployment/login -n login login=nginx:1.28-slim-v2"],
 "files": {"archive.yaml": "…"},
 "tasks": [{"id": "nightly-export", "area": "design", "minutes": 6, "namespace": "reports",
            "chapter": "tag05", "title": {"de": "…", "en": "…"},
            "text": {"de": ["…"], "en": ["…"]}, "hints": {"de": ["…"], "en": ["…"]},
            "checks": [{"id": "schedule", "points": 2, "keep": false, "de": "…", "en": "…"}],
            "solution": {"files": {}, "run": ["kubectl …"]}}]}
```

The task fields are those of the website's task model; `chapter` and `solution` are
optional. The version must be the one the index announces.

## Validation

A package is rejected (and not cached) if

- it has unknown fields anywhere, another `format`, or trailing data;
- it is larger than 4 MiB, has more than 64 files or a file larger than 256 KiB;
- a file name is empty, absolute (`/…`, `~…`), not clean, contains `..`, a hidden
  segment (`.…`), a backslash, a colon or control characters;
- area weights do not add up to 100, a task refers to an unknown area, an area has no
  task, ids are duplicated, minutes or points are out of range, `de` and `en` have a
  different number of lines, or a task has only `keep` checks;
- a setup command is not a single `kubectl` command (no pipes, redirections,
  variables, globs or command substitution), uses a subcommand other than
  `annotate`, `autoscale`, `cordon`, `create`, `delete`, `drain`, `expose`, `label`,
  `patch`, `rollout`, `scale`, `set`, `taint`, `uncordon`, or an option that reads
  files or selects another cluster or identity (`-f`, `-k`, `--from-file`,
  `--kubeconfig`, `--context`, `--server`, `--as`, …).

Setup commands run with kubectl inside the simulator process against the simulated
cluster; the simulator checks them again.

A package whose tasks or check points this version cannot grade is refused with the
request to update KubeDrill.

## Graders and parity with the website

The graders in `internal/exam` (`ckad.go`, `cka.go`) are a line-by-line port of
`grade.ts` and `grade-cka.ts` of the website, with the same task and check ids. They
read kubectl's JSON with the semantics of JavaScript (`value.go`: optional chaining,
strict equality, truthiness, `parseInt`, `String()`).

`internal/exam/testdata/fixtures/{ckad,cka}.json.gz` are shared test data: for every
test case of the website's grading tests (nothing done, sample solution, other ways,
typical mistakes, the whole world in one cluster) the results of the grader commands
and the files they read, recorded on the KubeDrill WebAssembly module, together with
what the TypeScript grader decided. `TestParityWithTypeScript` requires the Go graders
to decide every check point the same; `scripts/exam-fixtures/parity.test.ts` does the
same for the TypeScript graders.

`TestExamPackagesEndToEnd` (in `internal/daemon`, opt-in) runs real packages in the
simulator: nothing done gives no check point and every sample solution made of plain
kubectl commands gives all points. Set `KUBEDRILL_EXAM_PACKAGES` to a directory with
`ckad.json` and `cka.json`.

### Regenerating the fixtures

When the website's graders or tasks change, record new fixtures in a copy of the
website's `command-drills` (with `npm ci`):

1. Copy `scripts/exam-fixtures/record.ts` to `command-drills/src/exam/`.
2. In `grade.test.ts` and `grade-cka.test.ts`, call
   `record(id, results, shell.files(), g.check(results, shell.files()))` after each
   `cluster.probe(...)` (also per task in the whole-world tests) and
   `save(process.env.FIXTURE_OUT + "/<exam>.json", "<exam>")` in `afterAll`.
3. Run `KUBEDRILL_DIST=<kubedrill>/dist FIXTURE_OUT=<dir> npx vitest run src/exam/grade.test.ts src/exam/grade-cka.test.ts`
   (`make wasm` builds `dist/`).
4. `python3 scripts/exam-fixtures/mkfixtures.py <dir>/ckad.json internal/exam/testdata/fixtures/ckad.json.gz`
   (same for `cka`); it keeps only the files the graders read.
5. `go test ./internal/exam -run Parity` and, on the website side,
   `KUBEDRILL_FIXTURES=<kubedrill>/internal/exam/testdata/fixtures npx vitest run src/exam/parity.test.ts`.
