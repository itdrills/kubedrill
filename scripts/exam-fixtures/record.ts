/** Records grading cases for the Go ↔ TypeScript parity fixtures (copy into command-drills/src/exam/, see README.md). */
import { writeFileSync } from "node:fs";
import { expect } from "vitest";
import type { Files, ProbeResult } from "../cluster/client";
import { HOME } from "../cluster/shell";

export interface Recorded { name: string; task: string; results: ProbeResult[]; files: Record<string, string>; check: Record<string, boolean> }
export const recorded: Recorded[] = [];
const seen = new Map<string, number>();
export function record(task: string, results: ProbeResult[], files: Files, check: Record<string, boolean>): void {
  const base = `${expect.getState().currentTestName ?? "?"} [${task}]`;
  const n = (seen.get(base) ?? 0) + 1;
  seen.set(base, n);
  const home: Record<string, string> = {};
  for (const [k, v] of Object.entries(files)) if (k.startsWith(`${HOME}/`)) home[k.slice(HOME.length + 1)] = v;
  recorded.push({ name: `${base} #${n}`, task, results: results.map((r) => ({ code: r.code, stdout: r.stdout })), files: home, check });
}
export function save(path: string, exam: string): void {
  writeFileSync(path, JSON.stringify({ format: "kubedrill-exam-fixtures/v1", exam, cases: recorded }, null, 1) + "\n");
}
