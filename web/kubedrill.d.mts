// Types of kubedrill.mjs; see docs/browser.md.

export interface StartOptions {
  /** kubedrill.wasm: URL, Response, bytes or compiled module; default: next to kubedrill.mjs. */
  wasm?: string | URL | Response | BufferSource | WebAssembly.Module;
  /** wasm_exec.js of the same build; default: next to kubedrill.mjs. */
  wasmExec?: string | URL;
  /** Simulated seconds per real second; default 5. */
  speed?: number;
  /** Seed for generated names. */
  random?: string;
  env?: Record<string, string>;
}

export interface SeedOptions {
  /** Age of the cluster, e.g. "12d" (default). */
  clusterAge?: string;
  /** Age of objects without an age annotation; default "0s". */
  defaultAge?: string;
  /** Topology if the manifest has no Node objects. */
  nodes?: { name: string; controlPlane?: boolean; cpu: string; memory: string; ip: string }[];
  /** Leave out the ingress controller. */
  bare?: boolean;
}

/** One request of a command to the API server. */
export interface Access {
  verb: "get" | "list" | "watch" | "create" | "update" | "patch" | "delete" | "deletecollection";
  group?: string;
  resource: string;
  /** For example "log", "exec", "scale" or "status". */
  subresource?: string;
  namespace?: string;
  name?: string;
  labelSelector?: string;
  fieldSelector?: string;
  dryRun?: boolean;
  /** Options of logs and exec: container, previous, tailLines, command, ... */
  query?: Record<string, string[]>;
}

export interface RunOptions {
  onStdout?(text: string): void;
  onStderr?(text: string): void;
  onAccess?(access: Access): void;
  /** For "kubectl edit": returns the new text, or undefined to close the file unchanged. */
  editor?(file: { path: string; text: string }): string | undefined | Promise<string | undefined>;
}

export interface Result {
  /** Exit code; 130 after cancel(). */
  code: number;
  stdout: string;
  stderr: string;
  /** get, list and watch requests. */
  reads: Access[];
  /** All other requests. */
  writes: Access[];
}

export interface State {
  /** By "Kind.group/namespace/name". */
  objects: Record<string, Record<string, unknown>>;
  /** Deleted objects of the installation. */
  removed: string[];
  kubeconfig: {
    currentContext?: string;
    contexts?: Record<string, { cluster: string; user: string; namespace: string }>;
    clusters?: Record<string, string>;
    users?: Record<string, boolean>;
  };
}

export interface Snapshot {
  cluster: string;
  files: FileDump;
}

export interface FileDump {
  cwd: string;
  nodes: { path: string; mode: number; mtime: number; data?: Uint8Array }[];
}

export class MemFS {
  constructor(cwd?: string);
  cwd(): string;
  chdir(path: string): void;
  resolve(path: string): string;
  exists(path: string): boolean;
  isDirectory(path: string): boolean;
  mkdirp(path: string): void;
  writeFile(path: string, data: string | Uint8Array): void;
  readFile(path: string): Uint8Array;
  readText(path: string): string;
  list(path?: string): string[];
  remove(path: string): void;
  export(roots?: string[]): FileDump;
  import(dump: FileDump, roots?: string[]): void;
}

export class KubeDrill {
  private constructor();
  static start(options?: StartOptions): Promise<KubeDrill>;
  readonly fs: MemFS;
  run(args: string[], stdin?: string, options?: RunOptions): Promise<Result> & { cancel(): void };
  seed(yaml: string, options?: SeedOptions): Promise<void>;
  snapshot(): Promise<Snapshot>;
  restore(snapshot: Snapshot): Promise<void>;
  state(options?: { all?: boolean }): Promise<State>;
  advance(time: string | number): Promise<void>;
  stateAfter(
    snapshot: Snapshot,
    commands: (string[] | ({ args: string[]; stdin?: string } & RunOptions))[],
    options?: { settle?: string },
  ): Promise<{ state: State; results: Result[] }>;
}

/** Differences between two states; empty if they are equal. */
export function diffStates(a: State, b: State): { path: string; a: unknown; b: unknown }[];
