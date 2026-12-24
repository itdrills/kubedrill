# Exam parity fixtures

Tools to record the shared Go ↔ TypeScript grading fixtures in
`internal/exam/testdata/fixtures/`. See [docs/exams.md](../../docs/exams.md#regenerating-the-fixtures).

- `record.ts` – records each grading case of the website's tests (copy into `command-drills/src/exam/`).
- `mkfixtures.py` – turns the recording into the compact `*.json.gz` fixtures.
- `parity.test.ts` – the TypeScript side of the parity test (for the website repository).
