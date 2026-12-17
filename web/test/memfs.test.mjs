import assert from "node:assert/strict";
import { test } from "node:test";
import { promisify } from "node:util";

import { MemFS } from "../memfs.mjs";

const O = new MemFS().constants;
const call = (fs, name, ...args) => promisify((cb) => fs[name](...args, cb))();

test("files of the page and of Go are the same", async () => {
  const fs = new MemFS("/home/user");
  fs.writeFile("a/b.txt", "hello");
  const fd = await call(fs, "open", "a/b.txt", O.O_RDWR, 0);
  const buf = new Uint8Array(10);
  assert.equal(await call(fs, "read", fd, buf, 0, 10, null), 5);
  assert.equal(await call(fs, "read", fd, buf, 0, 10, null), 0);
  assert.equal(await call(fs, "write", fd, new TextEncoder().encode("!!"), 0, 2, null), 2);
  assert.equal(await call(fs, "write", fd, new TextEncoder().encode("J"), 0, 1, 0), 1);
  await call(fs, "close", fd);
  assert.equal(fs.readText("/home/user/a/b.txt"), "Jello!!");
  await assert.rejects(call(fs, "read", fd, buf, 0, 1, null), { code: "EBADF" });
});

test("open flags", async () => {
  const fs = new MemFS();
  await assert.rejects(call(fs, "open", "x", O.O_RDONLY, 0), { code: "ENOENT" });
  await assert.rejects(call(fs, "open", "no/x", O.O_CREAT | O.O_WRONLY, 0o600), { code: "ENOENT" });
  await call(fs, "open", "x", O.O_CREAT | O.O_EXCL | O.O_WRONLY, 0o600);
  await assert.rejects(call(fs, "open", "x", O.O_CREAT | O.O_EXCL, 0o600), { code: "EEXIST" });
  assert.equal((await call(fs, "stat", "x")).mode & 0o777, 0o600);
  fs.writeFile("x", "abc");
  const a = await call(fs, "open", "x", O.O_WRONLY | O.O_APPEND, 0);
  await call(fs, "write", a, new Uint8Array([100]), 0, 1, null);
  assert.equal(fs.readText("x"), "abcd");
  await call(fs, "open", "x", O.O_WRONLY | O.O_TRUNC, 0);
  assert.equal(fs.readText("x"), "");
  await assert.rejects(call(fs, "open", "x/y", O.O_RDONLY, 0), { code: "ENOTDIR" });
});

test("directories", async () => {
  const fs = new MemFS("/w");
  await call(fs, "mkdir", "d", 0o755);
  await assert.rejects(call(fs, "mkdir", "d", 0o755), { code: "EEXIST" });
  await assert.rejects(call(fs, "mkdir", "e/f", 0o755), { code: "ENOENT" });
  fs.writeFile("d/2", "");
  fs.writeFile("d/1", "");
  fs.writeFile("d/sub/3", "");
  assert.deepEqual(await call(fs, "readdir", "/w/d"), ["1", "2", "sub"]);
  await assert.rejects(call(fs, "rmdir", "d"), { code: "ENOTEMPTY" });
  await call(fs, "rename", "d", "n");
  assert.equal(fs.exists("n/sub/3"), true);
  assert.equal(fs.exists("d"), false);
  fs.chdir("n/sub");
  assert.equal(fs.resolve("../1"), "/w/n/1");
  assert.throws(() => fs.chdir("3"), { code: "ENOTDIR" });
  fs.remove("/w/n");
  assert.deepEqual(fs.list("/w"), []);
});

test("rename replaces files, unlink keeps open handles", async () => {
  const fs = new MemFS();
  fs.writeFile("a", "new");
  fs.writeFile("b", "old");
  await call(fs, "rename", "a", "b");
  assert.equal(fs.readText("b"), "new");
  const fd = await call(fs, "open", "b", O.O_RDONLY, 0);
  await call(fs, "unlink", "b");
  const buf = new Uint8Array(3);
  await call(fs, "read", fd, buf, 0, 3, null);
  assert.equal(new TextDecoder().decode(buf), "new");
  await assert.rejects(call(fs, "unlink", "b"), { code: "ENOENT" });
});

test("export and import", () => {
  const fs = new MemFS("/home/user");
  fs.writeFile("keep", "1");
  const dump = structuredClone(fs.export(["/home/user"]));
  fs.writeFile("keep", "2");
  fs.writeFile("extra", "");
  fs.import(dump, ["/home/user"]);
  assert.deepEqual(fs.list("/home/user"), ["keep"]);
  assert.equal(fs.readText("keep"), "1");
});

test("standard output and error go to the hooks", () => {
  const fs = new MemFS();
  const seen = [];
  fs.onStderr = (b) => seen.push(new TextDecoder().decode(b));
  fs.writeSync(2, new TextEncoder().encode("oops"));
  fs.writeSync(1, new TextEncoder().encode("dropped"));
  assert.deepEqual(seen, ["oops"]);
});
