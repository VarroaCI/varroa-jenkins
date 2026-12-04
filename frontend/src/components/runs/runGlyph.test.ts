import { describe, it, expect } from "vitest";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import {
  RUN_RESULTS,
  RUN_STATUSES,
  isTerminalRunStatus,
  runGlyph,
  runGlyphChar,
  runGlyphLabel,
  runLabel,
  runResultLabel,
  runTone,
} from "./runGlyph";
import { RUN_STATE_SAMPLES } from "../../test/runStates";

// The record store defines the run statuses the API answers. This file
// lives at frontend/src/components/runs/, so four levels up is the repo root.
const statusSource = join(import.meta.dirname, "../../../../internal/recordstore/ingest_common.go");

/** goRunStatuses reads the values of the runs.status const block of the record store. */
function goRunStatuses(): string[] {
  const src = readFileSync(statusSource, "utf8");
  const block = /\/\/ runs\.status values\.[\s\S]*?const \(([\s\S]*?)\)/.exec(src);
  if (!block) throw new Error("ingest_common.go holds no runs.status const block");
  return [...block[1].matchAll(/=\s*"([A-Z_]+)"/g)].map((m) => m[1]);
}

describe("RUN_STATUSES", () => {
  it("lists every runs.status value of the record store, and no other", () => {
    const go = goRunStatuses();
    expect(go.length).toBeGreaterThan(0);
    expect([...RUN_STATUSES].sort()).toEqual([...go].sort());
  });

  it.each(goRunStatuses().filter((s) => s !== "COMPLETED"))("gives %s a status mark of its own", (status) => {
    const glyph = runGlyph({ status });
    expect(glyph).not.toBe("other");
    if (status !== "QUEUED") expect(runGlyphLabel(glyph)).not.toBe("Queued");
  });

  it("gives a COMPLETED run the mark of its result", () => {
    expect(runGlyph({ status: "COMPLETED", result: "SUCCESS" })).toBe("success");
    expect(runGlyph({ status: "COMPLETED", result: "ABORTED" })).toBe("aborted");
  });
});

describe("runGlyph for a DUPLICATE run", () => {
  it.each([
    ["with no result", undefined],
    ["with a stored ABORTED result", "ABORTED"],
    ["with a stored SUCCESS result", "SUCCESS"],
  ])("answers duplicate %s", (_name, result) => {
    expect(runGlyph({ status: "DUPLICATE", result })).toBe("duplicate");
    expect(runGlyphLabel("duplicate")).toBe("Duplicate");
  });
});

// The product table of run states. A change here is a product decision.
// It names each state with its word, its tone, and its mark.
const STATE_TABLE: [name: string, word: string, tone: string, mark: string][] = [
  ["SUCCESS", "Passed", "ok", "✓"],
  ["FAILURE", "Failed", "bad", "✕"],
  ["UNSTABLE", "Unstable", "warn", "!"],
  ["ABORTED", "Aborted", "idle", "–"],
  ["INTERRUPTED", "Interrupted", "warn", "‖"],
  ["NOT_BUILT", "Not built", "idle", "·"],
  ["TRIGGER_FAILED", "Not started", "warn", "⊘"],
  ["DUPLICATE", "Duplicate", "idle", "="],
  ["RUNNING", "Running", "info", "●"],
  ["QUEUED", "Queued", "idle", "○"],
  ["WAITING", "Waiting for input", "warn", "?"],
];

describe("the run state table", () => {
  it.each(STATE_TABLE)("names %s %s with the %s tone and the mark %s", (name, word, tone, mark) => {
    const sample = RUN_STATE_SAMPLES.find((s) => s.name === name);
    if (!sample) throw new Error(`no sample named ${name}`);
    const glyph = runGlyph(sample);
    expect(runLabel(sample)).toBe(word);
    expect(runTone(glyph)).toBe(tone);
    expect(runGlyphChar(glyph)).toBe(mark);
  });

  it("holds one row for each sample, and each sample names one row", () => {
    expect(STATE_TABLE.map(([name]) => name).sort()).toEqual(RUN_STATE_SAMPLES.map((s) => s.name).sort());
  });

  it("holds one row for each runs.result value", () => {
    const names = STATE_TABLE.map(([name]) => name);
    expect(names).toEqual(expect.arrayContaining([...RUN_RESULTS]));
  });
});

describe("runResultLabel", () => {
  it("names a finished result for a Result filter option", () => {
    expect(runResultLabel("TRIGGER_FAILED")).toBe("Not started");
    expect(runResultLabel("INTERRUPTED")).toBe("Interrupted");
  });

  it("keeps an unknown result as its raw value", () => {
    expect(runResultLabel("SOMETHING_NEW")).toBe("SOMETHING_NEW");
  });
});

// The get_run MCP view repeats the word and the tone of each state. The
// view file is a plain HTML page, so this test reads its RUN_STATES object.
describe("the get_run MCP view", () => {
  it("names each run state with the word and the tone of runGlyph", () => {
    const html = readFileSync(join(import.meta.dirname, "../../../../internal/mcp/ui/get_run.html"), "utf8");
    const match = /var RUN_STATES = (\{[^\n]*\});/.exec(html);
    if (!match) throw new Error("get_run.html holds no RUN_STATES object");
    const views = JSON.parse(match[1]) as Record<string, [string, string]>;
    const expected: Record<string, [string, string]> = {};
    for (const sample of RUN_STATE_SAMPLES) {
      const key = sample.pendingInput ? "WAITING" : sample.status === "COMPLETED" ? (sample.result ?? "") : sample.status;
      expected[key] = [runLabel(sample), runTone(runGlyph(sample))];
    }
    expect(views).toEqual(expected);
  });
});

describe("runLabel", () => {
  it.each([
    [{ status: "QUEUED" }, "Queued", "idle"],
    [{ status: "RUNNING" }, "Running", "info"],
    [{ status: "RUNNING", pendingInput: true }, "Waiting for input", "warn"],
    [{ status: "DUPLICATE", result: "SUCCESS" }, "Duplicate", "idle"],
    [{ status: "COMPLETED", result: "SUCCESS" }, "Passed", "ok"],
  ])("names %o %s with the %s tone", (run, label, tone) => {
    expect(runLabel(run)).toBe(label);
    expect(runTone(runGlyph(run))).toBe(tone);
  });

  it("keeps the raw status of a state with no mark", () => {
    expect(runLabel({ status: "COMPLETED" })).toBe("COMPLETED");
    expect(runLabel({ status: "SOMETHING_NEW" })).toBe("SOMETHING_NEW");
  });
});

describe("isTerminalRunStatus", () => {
  it.each([
    ["QUEUED", false],
    ["RUNNING", false],
    ["COMPLETED", true],
    ["DUPLICATE", true],
    ["WAITING_INPUT", false],
    ["", false],
  ])("answers %s as terminal %s", (status, want) => {
    expect(isTerminalRunStatus(status)).toBe(want);
  });
});
