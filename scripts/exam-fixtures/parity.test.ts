/**
 * Parity test, TypeScript side: with the KubeDrill fixtures (internal/exam/testdata/fixtures/*.json.gz),
 * grade.ts and grade-cka.ts must decide exactly the recorded check points. The Go side checks the same
 * files (internal/exam/parity_test.go). KUBEDRILL_FIXTURES=<kubedrill>/internal/exam/testdata/fixtures
 */
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { gunzipSync } from "node:zlib";
import { describe, expect, it } from "vitest";
import { HOME } from "../cluster/shell";
import { GRADERS } from "./grade";
import { CKA_GRADERS } from "./grade-cka";

const DIR = process.env.KUBEDRILL_FIXTURES ?? "";
const BY_EXAM = { ckad: GRADERS, cka: CKA_GRADERS } as const;

describe.skipIf(!DIR)("graders decide like the KubeDrill fixtures", () => {
  for (const exam of ["ckad", "cka"] as const) {
    it(exam, () => {
      const fx = JSON.parse(gunzipSync(readFileSync(join(DIR, `${exam}.json.gz`))).toString("utf8"));
      expect(fx.format).toBe("kubedrill-exam-fixtures/v1");
      for (const c of fx.cases) {
        const files = Object.fromEntries(Object.entries(c.files as Record<string, string>).map(([k, v]) => [`${HOME}/${k}`, v]));
        expect(BY_EXAM[exam][c.task]!.check(c.results, files), c.name).toEqual(c.expected);
      }
    });
  }
});
