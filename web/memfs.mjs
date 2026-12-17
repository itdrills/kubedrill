// An in-memory file system with the part of Node's fs API that Go programs
// compiled to WebAssembly use (see syscall/fs_js.go in the Go sources).

const O = { O_RDONLY: 0, O_WRONLY: 1, O_RDWR: 2, O_CREAT: 0o100, O_EXCL: 0o200, O_TRUNC: 0o1000, O_APPEND: 0o2000, O_DIRECTORY: 0o200000 };
const DIR = 0o040000;
const FILE = 0o100000;

function fsError(code, path) {
  return Object.assign(new Error(`${code}: ${path ?? ""}`), { code });
}

export class MemFS {
  #nodes = new Map(); // absolute path -> { mode, data?, mtime, ino }
  #fds = new Map();
  #nextFd = 3;
  #nextIno = 1;
  #cwd = "/";

  /** Called with a Uint8Array for writes to file descriptor 1 and 2. */
  onStdout = null;
  onStderr = null;
  constants = O;

  constructor(cwd = "/") {
    this.#nodes.set("/", this.#node(DIR | 0o755));
    this.mkdirp(cwd);
    this.#cwd = cwd;
    // Go passes a callback and expects it to run later.
    const async = (name, fn) => {
      this[name] = (...args) => {
        const cb = args.pop();
        let result;
        try {
          result = fn.apply(this, args);
        } catch (err) {
          queueMicrotask(() => cb(err));
          return;
        }
        queueMicrotask(() => cb(null, result));
      };
    };
    async("open", this.#open);
    async("read", this.#read);
    async("write", this.#write);
    async("close", (fd) => { this.#fd(fd); this.#fds.delete(fd); });
    async("fsync", () => {});
    async("stat", (p) => this.#stat(p));
    async("lstat", (p) => this.#stat(p));
    async("fstat", (fd) => (fd < 3 ? this.#statOf(this.#node(0o020620)) : this.#statOf(this.#fd(fd).node)));
    async("mkdir", (p, mode = 0o777) => {
      p = this.resolve(p);
      if (this.#nodes.has(p)) throw fsError("EEXIST", p);
      this.#parent(p);
      this.#nodes.set(p, this.#node(DIR | (mode & 0o777)));
    });
    async("rmdir", (p) => {
      p = this.resolve(p);
      if (!this.#isDir(this.#get(p))) throw fsError("ENOTDIR", p);
      if (this.#children(p).length > 0) throw fsError("ENOTEMPTY", p);
      this.#nodes.delete(p);
    });
    async("unlink", (p) => {
      p = this.resolve(p);
      if (this.#isDir(this.#get(p))) throw fsError("EPERM", p);
      this.#nodes.delete(p);
    });
    async("rename", this.#rename);
    async("readdir", (p) => {
      p = this.resolve(p);
      if (!this.#isDir(this.#get(p))) throw fsError("ENOTDIR", p);
      return this.#children(p);
    });
    async("chmod", (p, mode) => { const n = this.#get(this.resolve(p)); n.mode = (n.mode & ~0o777) | (mode & 0o777); });
    async("fchmod", (fd, mode) => { const n = this.#fd(fd).node; n.mode = (n.mode & ~0o777) | (mode & 0o777); });
    async("truncate", (p, len) => this.#truncate(this.#get(this.resolve(p)), len));
    async("ftruncate", (fd, len) => this.#truncate(this.#fd(fd).node, len));
    async("utimes", (p, _atime, mtime) => { this.#get(this.resolve(p)).mtime = mtime * 1000; });
    for (const name of ["chown", "fchown", "lchown"]) async(name, () => {});
    for (const name of ["link", "symlink"]) async(name, () => { throw fsError("ENOSYS"); });
    async("readlink", (p) => { this.#get(this.resolve(p)); throw fsError("EINVAL", p); });
  }

  // ---- interface for the page ----------------------------------------------

  /** Absolute, normalized form of a path. */
  resolve(path) {
    const out = [];
    for (const s of (path.startsWith("/") ? path : `${this.#cwd}/${path}`).split("/")) {
      if (s === "..") out.pop();
      else if (s && s !== ".") out.push(s);
    }
    return "/" + out.join("/");
  }

  cwd() { return this.#cwd; }

  chdir(path) {
    const p = this.resolve(path);
    if (!this.#isDir(this.#get(p))) throw fsError("ENOTDIR", path);
    this.#cwd = p;
  }

  exists(path) { return this.#nodes.has(this.resolve(path)); }

  isDirectory(path) { return this.exists(path) && this.#isDir(this.#get(this.resolve(path))); }

  mkdirp(path) {
    let p = "";
    for (const s of this.resolve(path).split("/").slice(1)) {
      if (!s) continue;
      p += "/" + s;
      const n = this.#nodes.get(p);
      if (!n) this.#nodes.set(p, this.#node(DIR | 0o755));
      else if (!this.#isDir(n)) throw fsError("ENOTDIR", p);
    }
  }

  /** Writes a file (string or Uint8Array) and creates missing directories. */
  writeFile(path, data) {
    const p = this.resolve(path);
    this.mkdirp(p.slice(0, p.lastIndexOf("/")) || "/");
    const old = this.#nodes.get(p);
    if (old && this.#isDir(old)) throw fsError("EISDIR", path);
    const n = old ?? this.#node(FILE | 0o644);
    n.data = typeof data === "string" ? new TextEncoder().encode(data) : data.slice();
    n.mtime = Date.now();
    this.#nodes.set(p, n);
  }

  readFile(path) {
    const n = this.#get(this.resolve(path));
    if (this.#isDir(n)) throw fsError("EISDIR", path);
    return n.data.slice();
  }

  readText(path) { return new TextDecoder().decode(this.readFile(path)); }

  /** Names in a directory, sorted. */
  list(path = ".") {
    const p = this.resolve(path);
    if (!this.#isDir(this.#get(p))) throw fsError("ENOTDIR", path);
    return this.#children(p);
  }

  /** Removes a file or a directory with its content; missing paths are fine. */
  remove(path) {
    const p = this.resolve(path);
    for (const k of [...this.#nodes.keys()]) {
      if (k !== "/" && (k === p || k.startsWith(p === "/" ? "/" : p + "/"))) this.#nodes.delete(k);
    }
  }

  /** All files and directories below the given roots, for import(). */
  export(roots = ["/"]) {
    const out = { cwd: this.#cwd, nodes: [] };
    const abs = roots.map((r) => this.resolve(r));
    for (const [path, n] of this.#nodes) {
      if (!abs.some((r) => path === r || path.startsWith(r === "/" ? "/" : r + "/"))) continue;
      out.nodes.push({ path, mode: n.mode, mtime: n.mtime, data: n.data && n.data.slice() });
    }
    return out;
  }

  /** Replaces the given roots by the content of an export. */
  import(dump, roots = ["/"]) {
    for (const r of roots) this.remove(r);
    for (const { path, mode, mtime, data } of dump.nodes) {
      this.mkdirp(path.slice(0, path.lastIndexOf("/")) || "/");
      const n = this.#node(mode);
      n.mtime = mtime;
      if (data) n.data = data.slice();
      this.#nodes.set(path, n);
    }
    this.mkdirp(dump.cwd);
    this.#cwd = dump.cwd;
  }

  // ---- implementation ------------------------------------------------------

  #node(mode) {
    return { mode, data: (mode & 0o170000) === FILE ? new Uint8Array() : undefined, mtime: Date.now(), ino: this.#nextIno++ };
  }

  #isDir(n) { return (n.mode & 0o170000) === DIR; }

  #get(p) {
    const n = this.#nodes.get(p);
    if (n) return n;
    this.#parent(p);
    throw fsError("ENOENT", p);
  }

  #parent(p) {
    const parent = this.#nodes.get(p.slice(0, p.lastIndexOf("/")) || "/");
    if (!parent) throw fsError("ENOENT", p);
    if (!this.#isDir(parent)) throw fsError("ENOTDIR", p);
  }

  #children(p) {
    const prefix = p === "/" ? "/" : p + "/";
    const out = [];
    for (const k of this.#nodes.keys()) {
      if (k.length > prefix.length && k.startsWith(prefix) && !k.includes("/", prefix.length)) out.push(k.slice(prefix.length));
    }
    return out.sort();
  }

  #fd(fd) {
    const h = this.#fds.get(fd);
    if (!h) throw fsError("EBADF");
    return h;
  }

  #statOf(n) {
    const size = n.data?.length ?? 0;
    const type = n.mode & 0o170000;
    return {
      dev: 1, ino: n.ino, mode: n.mode, nlink: 1, uid: 1000, gid: 1000, rdev: 0, size, blksize: 4096, blocks: Math.ceil(size / 512),
      atimeMs: n.mtime, mtimeMs: n.mtime, ctimeMs: n.mtime, isDirectory: () => type === DIR, isFile: () => type === FILE,
    };
  }

  #stat(p) { return this.#statOf(this.#get(this.resolve(p))); }

  #open(path, flags = 0, mode = 0o666) {
    const p = this.resolve(path);
    let node = this.#nodes.get(p);
    if (!node) {
      if (!(flags & O.O_CREAT)) return this.#get(p);
      this.#parent(p);
      node = this.#node(FILE | (mode & 0o777));
      this.#nodes.set(p, node);
    } else if (flags & O.O_CREAT && flags & O.O_EXCL) {
      throw fsError("EEXIST", path);
    } else if (this.#isDir(node)) {
      if (flags & (O.O_WRONLY | O.O_RDWR)) throw fsError("EISDIR", path);
    } else if (flags & O.O_DIRECTORY) {
      throw fsError("ENOTDIR", path);
    } else if (flags & O.O_TRUNC) {
      node.data = new Uint8Array();
    }
    const fd = this.#nextFd++;
    // The handle keeps the node, so a file stays readable after its removal.
    this.#fds.set(fd, { node, pos: 0, flags });
    return fd;
  }

  #read(fd, buf, offset, length, position) {
    if (fd === 0) return 0;
    const h = this.#fd(fd);
    if (this.#isDir(h.node)) throw fsError("EISDIR");
    if (h.flags & O.O_WRONLY) throw fsError("EBADF");
    const at = position ?? h.pos;
    const part = h.node.data.subarray(at, at + length);
    buf.set(part, offset);
    if (position == null) h.pos += part.length;
    return part.length;
  }

  #write(fd, buf, offset, length, position) {
    const part = buf.subarray(offset, offset + length);
    if (fd < 3) {
      (fd === 2 ? this.onStderr : this.onStdout)?.(part.slice());
      return length;
    }
    const h = this.#fd(fd);
    if (!(h.flags & (O.O_WRONLY | O.O_RDWR))) throw fsError("EBADF");
    const old = h.node.data;
    const at = position ?? (h.flags & O.O_APPEND ? old.length : h.pos);
    const data = new Uint8Array(Math.max(old.length, at + length));
    data.set(old);
    data.set(part, at);
    h.node.data = data;
    h.node.mtime = Date.now();
    if (position == null) h.pos = at + length;
    return length;
  }

  /** Used by the Go runtime for its own messages. */
  writeSync(fd, buf) { return this.#write(fd, buf, 0, buf.length, null); }

  #truncate(node, length) {
    const data = new Uint8Array(length);
    data.set(node.data.subarray(0, length));
    node.data = data;
    node.mtime = Date.now();
  }

  #rename(from, to) {
    from = this.resolve(from);
    to = this.resolve(to);
    const node = this.#get(from);
    this.#parent(to);
    if (from === to) return;
    const target = this.#nodes.get(to);
    if (target && this.#isDir(target)) throw fsError(this.#isDir(node) ? "ENOTEMPTY" : "EISDIR", to);
    if (target && this.#isDir(node)) throw fsError("ENOTDIR", to);
    if (this.#isDir(node)) {
      if (to.startsWith(from + "/")) throw fsError("EINVAL", to);
      for (const [k, n] of [...this.#nodes]) {
        if (k.startsWith(from + "/")) {
          this.#nodes.delete(k);
          this.#nodes.set(to + k.slice(from.length), n);
        }
      }
    }
    this.#nodes.delete(from);
    this.#nodes.set(to, node);
  }
}
