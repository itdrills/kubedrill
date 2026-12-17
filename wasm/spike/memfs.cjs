// Kleines Dateisystem im Speicher fuer wasm_exec.js (nur was Go braucht)
module.exports = function memfs(files, onWrite) {
  const C = { O_WRONLY: 1, O_RDWR: 2, O_CREAT: 64, O_TRUNC: 512, O_APPEND: 1024, O_EXCL: 128, O_DIRECTORY: 65536 };
  const dirs = new Set(["/", "/home", "/home/user", "/tmp"]); const fds = new Map(); let next = 10;
  const cwd = () => "/home/user";
  const abs = (p) => { const out = []; for (const s of (p.startsWith("/") ? p : cwd() + "/" + p).split("/")) { if (s === "..") out.pop(); else if (s && s !== ".") out.push(s); } return "/" + out.join("/"); };
  const err = (code) => Object.assign(new Error(code), { code });
  const stat = (p) => { const f = files.get(p), d = dirs.has(p); if (!f && !d) throw err("ENOENT"); const size = f ? f.length : 0;
    return { dev: 1, ino: 1, mode: d ? 0o40755 : 0o100644, nlink: 1, uid: 1000, gid: 1000, rdev: 0, size, blksize: 4096, blocks: 1, atimeMs: 0, mtimeMs: 0, ctimeMs: 0, isDirectory: () => d }; };
  const w = (fn) => (...a) => { const cb = a.pop(); let r; try { r = fn(...a); } catch (e) { return void queueMicrotask(() => cb(e)); } queueMicrotask(() => cb(null, r)); };
  const write = (fd, buf, off, len, pos) => { const b = buf.subarray(off, off + len); if (fd < 10) { onWrite(fd, b); return len; } const h = fds.get(fd); const old = files.get(h.p); const at = pos ?? (h.append ? old.length : h.pos); const n = new Uint8Array(Math.max(old.length, at + len)); n.set(old); n.set(b, at); files.set(h.p, n); h.pos = at + len; return len; };
  return { constants: C,
    writeSync: (fd, buf) => write(fd, buf, 0, buf.length, null),
    write: w(write),
    open: w((p, fl) => { p = abs(p); const ex = files.has(p); if (!ex && !dirs.has(p)) { if (!(fl & C.O_CREAT)) throw err("ENOENT"); files.set(p, new Uint8Array()); } else if (fl & C.O_EXCL) throw err("EEXIST"); else if (ex && fl & C.O_TRUNC) files.set(p, new Uint8Array()); fds.set(next, { p, pos: 0, append: !!(fl & C.O_APPEND) }); return next++; }),
    read: w((fd, buf, off, len, pos) => { const h = fds.get(fd); if (!h) throw err("EBADF"); const d = files.get(h.p); if (!d) throw err("EISDIR"); const at = pos ?? h.pos; const part = d.subarray(at, at + len); buf.set(part, off); if (pos == null) h.pos += part.length; return part.length; }),
    close: w((fd) => void fds.delete(fd)), fsync: w(() => {}),
    stat: w((p) => stat(abs(p))), lstat: w((p) => stat(abs(p))), fstat: w((fd) => stat(fds.get(fd)?.p ?? "/")),
    mkdir: w((p) => void dirs.add(abs(p))), rmdir: w((p) => void dirs.delete(abs(p))), unlink: w((p) => { if (!files.delete(abs(p))) throw err("ENOENT"); }),
    rename: w((a, b) => { files.set(abs(b), files.get(abs(a))); files.delete(abs(a)); }),
    readdir: w((p) => { p = abs(p); if (!dirs.has(p)) throw err("ENOENT"); const pre = p === "/" ? "/" : p + "/"; return [...new Set([...files.keys(), ...dirs].filter((k) => k.startsWith(pre) && k !== p).map((k) => k.slice(pre.length).split("/")[0]))]; }),
    chmod: w(() => {}), fchmod: w(() => {}), chown: w(() => {}), fchown: w(() => {}), lchown: w(() => {}), utimes: w(() => {}), ftruncate: w(() => {}), truncate: w(() => {}), link: w(() => { throw err("ENOSYS"); }), symlink: w(() => { throw err("ENOSYS"); }), readlink: w(() => { throw err("EINVAL"); }) };
};
