import { describe, it, expect } from "vitest";
import { readdirSync, readFileSync, statSync } from "node:fs";
import { join, relative, sep } from "node:path";
import { RUN_RESULTS } from "./runGlyph";

// This file lives at frontend/src/components/runs/, so two levels up is src/.
const SRC = join(import.meta.dirname, "../..");

/** EXEMPT names each file that compares a result code for a reason other than the run state word and tone. */
const EXEMPT: Record<string, string> = {
  "components/activityTimeline.util.ts": "a Jenkins activity event, not a run record",
  "pages/pipelines/JobHealthCard.tsx": "the health rule counts results",
  "pages/pipelines/QualityCard.tsx": "the quality gate status",
  "pages/pipelines/StageGraph.tsx": "the stage status rule",
};

/** RUN_GLYPH_SOURCE is the one file that defines the run states. */
const RUN_GLYPH_SOURCE = "components/runs/runGlyph.ts";

/** sourceFiles lists the non-test source files under dir. */
function sourceFiles(dir: string): string[] {
  return readdirSync(dir).flatMap((name) => {
    const path = join(dir, name);
    if (statSync(path).isDirectory()) return name === "test" ? [] : sourceFiles(path);
    if (!/\.tsx?$/.test(name) || /\.test\./.test(name)) return [];
    return [path];
  });
}

const files = sourceFiles(SRC)
  .map((path) => ({ rel: relative(SRC, path).split(sep).join("/"), text: readFileSync(path, "utf8") }))
  .filter((f) => f.rel !== RUN_GLYPH_SOURCE);

const CODES = RUN_RESULTS.join("|");
// A result code compared with == or != or named in a case.
const RESULT_COMPARE = new RegExp(
  `[!=]==\\s*["'](${CODES})["']|["'](${CODES})["']\\s*[!=]==|case\\s+["'](${CODES})["']`,
);
const RECORD_TYPE = /Record<\s*RunGlyph\s*,/;

describe("run state rules", () => {
  it("no file other than runGlyph.ts keeps its own record of run states", () => {
    expect(files.filter((f) => RECORD_TYPE.test(f.text)).map((f) => f.rel)).toEqual([]);
  });

  it("no file compares a result code outside the exempt list", () => {
    const hits = files.filter((f) => !(f.rel in EXEMPT) && RESULT_COMPARE.test(f.text)).map((f) => f.rel);
    expect(hits).toEqual([]);
  });

  it.each(Object.keys(EXEMPT))("%s is still an exempt file that compares a result code", (rel) => {
    const file = files.find((f) => f.rel === rel);
    expect(file, rel).toBeDefined();
    expect(RESULT_COMPARE.test(file?.text ?? ""), rel).toBe(true);
  });
});
