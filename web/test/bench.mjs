// Measures the start time and typical commands: node web/test/bench.mjs
import { readFile } from "node:fs/promises";

import { KubeDrill } from "../../dist/kubedrill.mjs";

const ms = (t) => `${Math.round(performance.now() - t)} ms`;
let memory;
const { instantiate } = WebAssembly;
WebAssembly.instantiate = async (...args) => {
  const instance = await instantiate(...args);
  memory = instance.exports.mem;
  return instance;
};
const bytes = await readFile(new URL("../../dist/kubedrill.wasm", import.meta.url));
let t = performance.now();
const wasm = await WebAssembly.compile(bytes);
console.log("compile", ms(t));
t = performance.now();
const kd = await KubeDrill.start({ wasm });
console.log("start (seeded, ready for the first command)", ms(t));
t = performance.now();
const snapshot = await kd.snapshot();
console.log("snapshot", ms(t), `${Math.round(snapshot.cluster.length / 1000)} kB`);
for (const line of ["get nodes", "get nodes", "run web --image=nginx", "wait --for=condition=Ready pod/web", "get pods -A -o wide", "describe pod web", "exec web -- env", "explain pod.spec", "create deploy a --image=nginx --replicas=3", "get all -A"]) {
  t = performance.now();
  const r = await kd.run(line.split(" "));
  console.log(`kubectl ${line}`, ms(t), r.code === 0 ? "" : r.stderr);
}
t = performance.now();
await kd.advance("60s");
console.log("advance 60s", ms(t));
t = performance.now();
await kd.restore(snapshot);
console.log("restore", ms(t));
console.log("memory", `module ${Math.round(memory.buffer.byteLength / 1e6)} MB, process ${Math.round(process.memoryUsage().rss / 1e6)} MB`);
process.exit();
