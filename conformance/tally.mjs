// A node --test reporter: pass / fail / skip per test file, as TSV — what BASELINE.md is made of.
//   run.sh --test-reporter="$PWD/conformance/tally.mjs" --test-reporter-destination=out.tsv
// Every test counts (cancelled ones as failures); a suite counts only when its OWN body threw, so a
// file whose describe() blew up before declaring a test still shows as a failure, not as nothing.
import path from "node:path";

export default async function* tally(source) {
  const files = new Map();
  for await (const { type, data } of source) {
    if (type !== "test:pass" && type !== "test:fail") continue;
    const suiteBroke = type === "test:fail" && data.details?.error?.failureType === "testCodeFailure";
    if (data.details?.type === "suite" && !suiteBroke) continue;
    // cwd is conformance/ (Go target) or the mirror, whose test/ is this tree (TypeScript target).
    const file = path.relative(process.cwd(), data.file ?? "?").replace(/^test\//, "");
    const row = files.get(file) ?? { pass: 0, fail: 0, skip: 0 };
    if (data.skip || data.todo) row.skip++;
    else if (type === "test:pass") row.pass++;
    else row.fail++;
    files.set(file, row);
  }
  yield "file\tpass\tfail\tskip\n";
  for (const [file, r] of [...files].sort(([a], [b]) => a.localeCompare(b))) {
    yield `${file}\t${r.pass}\t${r.fail}\t${r.skip}\n`;
  }
}
