// KubeDrill for the browser and Node: a simulated Kubernetes cluster and the
// real kubectl, compiled to WebAssembly. See docs/browser.md.
import { MemFS } from "./memfs.mjs";

export { MemFS };

const HOME = "/home/user";
const KUBECONFIG = `${HOME}/.kube/config`;
const CACHE = `${HOME}/.kube/cache`;
const ROOTS = [HOME, "/tmp"];

const clone = (x) => JSON.parse(JSON.stringify(x));

// Go programs find their environment in global variables; they are only set
// while a module starts, so modules start one after the other.
let starting = Promise.resolve();

/** A decoder for output that may be cut inside a character. */
function textSink(onText) {
  const decoder = new TextDecoder();
  let all = "";
  const push = (s) => {
    if (!s) return;
    all += s;
    onText?.(s);
  };
  return { write: (bytes) => push(decoder.decode(bytes, { stream: true })), end: () => { push(decoder.decode()); return all; } };
}

async function loadGo(url) {
  if (!globalThis.Go) {
    // wasm_exec.js also defines stand-ins for Node globals; other code on the
    // page could mistake them for Node.
    const missing = ["fs", "process", "path"].filter((k) => !(k in globalThis));
    await import(url);
    for (const k of missing) delete globalThis[k];
  }
  return globalThis.Go;
}

async function compile(source) {
  if (source instanceof WebAssembly.Module) return source;
  if (source instanceof ArrayBuffer || ArrayBuffer.isView(source)) return WebAssembly.compile(source);
  const response = await (typeof source === "string" || source instanceof URL ? fetch(source) : source);
  if (!response.ok) throw new Error(`cannot load kubedrill.wasm: HTTP ${response.status}`);
  if (response.headers.get("content-type")?.startsWith("application/wasm")) return WebAssembly.compileStreaming(response);
  return WebAssembly.compile(await response.arrayBuffer());
}

export class KubeDrill {
  /** The files the learner sees; the working directory is /home/user. */
  fs;
  #api;
  #runs = new Set();
  #stopped = false;

  /**
   * Starts a cluster.
   * @param {object} options
   * @param options.wasm      URL, Response, bytes or WebAssembly.Module of kubedrill.wasm
   * @param options.wasmExec  URL of wasm_exec.js (default: next to this file)
   * @param options.speed     simulated seconds per real second (default 5)
   * @param options.random    seed for generated names and IPs
   * @param options.env       additional environment variables
   */
  static async start({ wasm = new URL("./kubedrill.wasm", import.meta.url), wasmExec = new URL("./wasm_exec.js", import.meta.url), speed = 5, random, env = {} } = {}) {
    const [module, Go] = await Promise.all([compile(wasm), loadGo(String(wasmExec))]);
    const previous = starting;
    let release;
    starting = new Promise((resolve) => { release = resolve; });
    await previous;
    try {
      const self = new KubeDrill();
      await self.#boot(module, Go, { speed, random, env });
      await self.seed("");
      return self;
    } finally {
      release();
    }
  }

  async #boot(module, Go, { speed, random, env }) {
    const fs = new MemFS(HOME);
    fs.mkdirp("/tmp");
    this.fs = fs;
    const process = {
      pid: 1, ppid: 0, umask: () => 0o022, getuid: () => 1000, geteuid: () => 1000, getgid: () => 1000, getegid: () => 1000, getgroups: () => [1000],
      cwd: () => fs.cwd(), chdir: (p) => fs.chdir(p),
    };
    const go = new Go();
    go.env = { HOME, USER: "user", PATH: "/usr/local/bin:/usr/bin:/bin", TMPDIR: "/tmp", TZ: "UTC", EDITOR: "vi", KUBECONFIG, ...env };
    let crash = "";
    go.importObject.gojs["runtime.wasmWrite"] = (sp) => {
      // Messages of the Go runtime itself, that is, of a crash.
      const view = new DataView(go.mem.buffer);
      sp >>>= 0;
      const at = Number(view.getBigInt64(sp + 16, true));
      crash += new TextDecoder().decode(new Uint8Array(go.mem.buffer, at, view.getInt32(sp + 24, true)));
    };
    const globals = { fs, process, path: { resolve: (...p) => p.reduce((a, b) => (b.startsWith("/") ? b : `${a}/${b}`)) }, kubedrillOptions: { speed, random } };
    const saved = new Map();
    const instance = await WebAssembly.instantiate(module, go.importObject);
    this.#api = await new Promise((resolve, reject) => {
      globals.kubedrillReady = resolve;
      for (const [k, value] of Object.entries(globals)) {
        saved.set(k, Object.getOwnPropertyDescriptor(globalThis, k));
        Object.defineProperty(globalThis, k, { value, configurable: true, writable: true });
      }
      try {
        go.run(instance).then(() => {
          this.#stopped = true;
          const err = new Error(`kubedrill ended unexpectedly\n${crash}`);
          reject(err);
          for (const run of this.#runs) run.fail(err);
        });
      } catch (err) {
        reject(err);
      }
    }).finally(() => {
      for (const [k, d] of saved) {
        if (d) Object.defineProperty(globalThis, k, d);
        else delete globalThis[k];
      }
    });
  }

  #check() {
    if (this.#stopped) throw new Error("kubedrill is not running");
  }

  /**
   * Runs kubectl with the given arguments (without "kubectl").
   * @param {string[]} args
   * @param {string} stdin
   * @param {object} options  onStdout(text), onStderr(text), onAccess(access) while the command runs;
   *                          editor({path, text}) for "kubectl edit": returns the new text, or undefined to close without changes
   * @returns {Promise<{code: number, stdout: string, stderr: string, reads: object[], writes: object[]}> & {cancel(): void}}
   */
  run(args, stdin = "", { onStdout, onStderr, onAccess, editor } = {}) {
    if (!Array.isArray(args) || args.some((a) => typeof a !== "string")) throw new TypeError("args must be an array of strings");
    this.#check();
    const out = textSink(onStdout);
    const err = textSink(onStderr);
    const reads = [];
    const writes = [];
    let stop;
    const entry = {};
    const promise = new Promise((resolve, reject) => {
      entry.fail = reject;
      this.#runs.add(entry);
      stop = this.#api.run(args, stdin ?? "", {
        stdout: out.write,
        stderr: err.write,
        access: (json) => {
          const a = JSON.parse(json);
          (["get", "list", "watch"].includes(a.verb) ? reads : writes).push(a);
          onAccess?.(a);
        },
        edit: async (path) => {
          if (!editor) throw new Error("no editor available");
          const text = await editor({ path, text: this.fs.readText(path) });
          if (typeof text === "string") this.fs.writeFile(path, text);
        },
        done: (code) => {
          this.#runs.delete(entry);
          resolve({ code, stdout: out.end(), stderr: err.end(), reads, writes });
        },
      });
    });
    promise.cancel = () => stop();
    return promise;
  }

  /**
   * Replaces the cluster by a new one with the objects of a manifest and
   * writes an admin kubeconfig.
   * @param {string} yaml
   * @param {object} options  clusterAge ("12d"), defaultAge ("0s"), bare (no ingress controller),
   *                          nodes [{name, controlPlane, cpu, memory, ip}]
   */
  async seed(yaml, options = {}) {
    this.#check();
    const kubeconfig = await this.#api.seed(yaml, JSON.stringify(options));
    this.fs.remove(CACHE);
    this.fs.writeFile(KUBECONFIG, kubeconfig);
  }

  /** Everything needed to return to this moment: cluster, time and files. */
  async snapshot() {
    this.#check();
    this.fs.remove(CACHE);
    return { cluster: await this.#api.snapshot(), files: this.fs.export(ROOTS) };
  }

  async restore(snapshot) {
    this.#check();
    await this.#api.restore(snapshot.cluster);
    this.fs.import(snapshot.files, ROOTS);
  }

  /**
   * The comparable state: without identifiers, times, status, random names
   * and values the cluster chose. Objects of the installation and of
   * controllers appear only if somebody changed them, or with all = true.
   */
  async state({ all = false } = {}) {
    this.#check();
    return JSON.parse(await this.#api.state(all ? "all" : ""));
  }

  /** Lets simulated time pass at once, e.g. "30s" or 30 (seconds). */
  async advance(time) {
    this.#check();
    await this.#api.advance(typeof time === "number" ? `${time}s` : time);
  }

  /**
   * The state after running commands from a snapshot; afterwards the current
   * state is back. Use it for the reference solution.
   * @param {object} snapshot
   * @param {(string[] | {args: string[], stdin?: string, editor?: Function})[]} commands
   */
  async stateAfter(snapshot, commands, { settle = "60s" } = {}) {
    const current = await this.snapshot();
    try {
      await this.restore(snapshot);
      const results = [];
      for (const c of commands) {
        const { args, stdin, ...options } = Array.isArray(c) ? { args: c } : c;
        results.push(await this.run(args, stdin, options));
      }
      await this.advance(settle);
      return { state: await this.state(), results };
    } finally {
      await this.restore(current);
    }
  }
}

/**
 * Compares two states of KubeDrill.state().
 * @returns {{path: string, a: any, b: any}[]} the differences; empty if equal
 */
export function diffStates(a, b) {
  const out = [];
  const isObject = (x) => x !== null && typeof x === "object";
  const walk = (x, y, path) => {
    if (isObject(x) && isObject(y) && Array.isArray(x) === Array.isArray(y)) {
      for (const k of new Set([...Object.keys(x), ...Object.keys(y)])) walk(x[k], y[k], [...path, k]);
    } else if (x !== y) {
      out.push({ path: path.join(" > "), a: x, b: y });
    }
  };
  walk(clone(a), clone(b), []);
  return out;
}
