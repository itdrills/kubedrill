// Tests of the WebAssembly build; run them with "make test-wasm".
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { after, before, beforeEach, test } from "node:test";

import { KubeDrill, diffStates } from "../../dist/kubedrill.mjs";

const SEED = `
apiVersion: v1
kind: Namespace
metadata: {name: shop}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  namespace: shop
  annotations:
    kubedrill.itdrills.github.io/age: 3d
    kubedrill.itdrills.github.io/pod-names: api-7c9d8b6f5-abcde
spec:
  selector: {matchLabels: {app: api}}
  template:
    metadata: {labels: {app: api}}
    spec: {containers: [{name: api, image: "nginx:1.27"}]}
`;

let kd;
let fresh;
// Splits at blanks; enough for these tests.
const kubectl = (line, stdin, options) => kd.run(line.split(" "), stdin, options);
const ok = async (line, stdin, options) => {
  const r = await kubectl(line, stdin, options);
  assert.equal(r.code, 0, `kubectl ${line}: ${r.stderr}`);
  return r;
};

before(async () => {
  const wasm = await readFile(new URL("../../dist/kubedrill.wasm", import.meta.url));
  kd = await KubeDrill.start({ wasm });
  await kd.seed(SEED);
  fresh = await kd.snapshot();
});
beforeEach(() => kd.restore(fresh));
after(() => setImmediate(() => process.exit())); // the simulated clock never stops

test("the start leaves no global variables", () => {
  for (const k of ["fs", "path", "kubedrillReady", "kubedrillOptions"]) assert.equal(k in globalThis, false, k);
  assert.equal(typeof process.versions.node, "string");
});

test("seeded objects have age, node and fixed names", async () => {
  const { stdout } = await ok("get pods -n shop -o wide");
  assert.match(stdout, /api-7c9d8b6f5-abcde +1\/1 +Running +0 +3d .*kubedrill-worker/);
});

test("version, code and error output", async () => {
  assert.match((await ok("version")).stdout, /Client Version: v1\.37\.2[\s\S]*Server Version: v1\.37\.2/);
  const r = await kubectl("get pod nope");
  assert.equal(r.code, 1);
  assert.equal(r.stdout, "");
  assert.equal(r.stderr, 'Error from server (NotFound): pods "nope" not found\n');
});

test("standard input and files", async () => {
  await ok("apply -f -", "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}\ndata: {k: ä}\n");
  assert.equal((await ok("get cm a -o jsonpath={.data.k}")).stdout, "ä");
  kd.fs.writeFile("k/kustomization.yaml", "namePrefix: x-\nresources: [cm.yaml]\n");
  kd.fs.writeFile("k/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: b}\n");
  await ok("apply -k k");
  await ok("get cm x-b");
});

test("reads and writes are reported", async () => {
  const r = await ok("get pods -n shop -l app=api");
  assert.deepEqual(r.reads, [{ verb: "list", resource: "pods", namespace: "shop", labelSelector: "app=api" }]);
  assert.deepEqual(r.writes, []);
  const w = await ok("delete pod -n shop api-7c9d8b6f5-abcde --wait=false");
  assert.equal(w.writes[0].verb, "delete");
});

test("cancel ends a watch", async () => {
  let seen;
  const first = new Promise((resolve) => { seen = resolve; });
  const run = kubectl("get pods -n shop -w", "", { onStdout: seen });
  assert.match(await first, /NAME|api-/);
  run.cancel();
  assert.equal((await run).code, 130);
  await ok("get nodes");
});

test("exec, logs and copy", async () => {
  assert.match((await ok("exec -n shop deploy/api -- env")).stdout, /HOSTNAME=api-7c9d8b6f5-abcde/);
  assert.equal((await ok("exec -i -n shop api-7c9d8b6f5-abcde -- cat", "hi\n")).stdout, "hi\n");
  assert.match((await ok("logs -n shop deploy/api")).stdout, /nginx/);
  kd.fs.writeFile("in.txt", "copied\n");
  await ok("cp in.txt shop/api-7c9d8b6f5-abcde:/tmp/in.txt");
  await ok("cp shop/api-7c9d8b6f5-abcde:/tmp/in.txt out.txt");
  assert.equal(kd.fs.readText("out.txt"), "copied\n");
});

test("direct output to standard error is captured", async () => {
  await ok("apply -f -", "apiVersion: v1\nkind: Pod\nmetadata: {name: two}\nspec: {containers: [{name: a, image: nginx}, {name: b, image: redis}]}\n");
  await ok("wait --for=condition=Ready pod/two --timeout=60s");
  assert.match((await ok("exec two -- hostname")).stderr, /Defaulted container "a" out of: a, b/);
});

test("edit calls the editor of the page", async () => {
  const r = await ok("edit deploy api -n shop", "", { editor: ({ text }) => text.replace("replicas: 1", "replicas: 3") });
  assert.match(r.stdout, /deployment.apps\/api edited/);
  await ok("rollout status deploy/api -n shop");
  const none = await kubectl("edit deploy api -n shop", "", { editor: () => undefined });
  assert.match(none.stdout + none.stderr, /Edit cancelled, no changes made/);
});

test("diff works without an external program", async () => {
  const r = await kubectl("diff -f -", "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: api, namespace: shop}\nspec: {replicas: 4, selector: {matchLabels: {app: api}}, template: {metadata: {labels: {app: api}}, spec: {containers: [{name: api, image: 'nginx:1.27'}]}}}\n");
  assert.equal(r.code, 1, r.stderr);
  assert.match(r.stdout, /\+ +replicas: 4/);
});

test("the state decides, not the spelling", async () => {
  await ok("-n shop scale --replicas 3 deployment/api");
  await kd.advance("60s");
  const mine = await kd.state();
  const right = await kd.stateAfter(fresh, [["scale", "deploy", "api", "--replicas=3", "-n", "shop"]]);
  assert.deepEqual(diffStates(mine, right.state), []);
  const wrong = await kd.stateAfter(fresh, [["scale", "deploy", "api", "--replicas=2", "-n", "shop"]]);
  assert.deepEqual(diffStates(mine, wrong.state), [{ path: "objects > Deployment.apps/shop/api > spec > replicas", a: 3, b: 2 }]);
  // The learner's cluster is untouched by the reference.
  assert.match((await ok("get deploy -n shop api")).stdout, /3\/3/);
});

test("the namespace of the context is part of the state", async () => {
  const before = await kd.state();
  await ok("config set-context --current --namespace=shop");
  assert.equal(diffStates(before, await kd.state()).length, 1);
  assert.match((await ok("get pods")).stdout, /api-/);
});

test("several commands at the same time", async () => {
  const all = await Promise.all(["get nodes", "get pods -A", "get pod nope", "describe deploy -n shop api"].map((l) => kubectl(l)));
  assert.deepEqual(all.map((r) => r.code), [0, 0, 1, 0]);
});

test("errors of the interface", async () => {
  await assert.rejects(kd.seed("kind: Nope\napiVersion: v1\nmetadata: {name: x}\n"), /Nope/);
  await assert.rejects(kd.seed("", { nope: 1 }), /nope/);
  await assert.rejects(kd.restore({ cluster: "{}", files: fresh.files }), /not a KubeDrill snapshot/);
  assert.throws(() => kd.run("get pods"), TypeError);
  await ok("get pods -n shop");
});
