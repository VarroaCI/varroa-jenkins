import { describe, expect, it } from "vitest";
import { buildStageTree } from "./stageTree";
import { cutName, cutReason, describeStage, timeText } from "./stageText";

const node = (over = {}) =>
  buildStageTree([{ stageId: "1", name: "Test", status: "FAILURE", durationMs: 90_000, ...over }]).nodes[0];

describe("describeStage", () => {
  it("holds the name, the status word, the duration, and the reason", () => {
    expect(describeStage(node({ error: "exit code 1\nmore" }))).toBe("Test: Failed, 1m 30s. exit code 1");
    expect(describeStage(node({ status: "SKIPPED" }))).toBe("Test: Skipped");
  });

  it("gives no time to a stage that did not run, and a dash to a stage with no time", () => {
    for (const status of ["SKIPPED", "NOT_EXECUTED", "NOT_BUILT"]) expect(timeText(node({ status }))).toBe("");
    expect(timeText(node({ durationMs: undefined }))).toBe("—");
  });
});

describe("cut text", () => {
  it("keeps a name of 22 characters and cuts a name of 23", () => {
    expect(cutName("a".repeat(22))).toBe("a".repeat(22));
    expect(cutName("a".repeat(23))).toBe(`${"a".repeat(21)}…`);
  });

  it("cuts a long reason", () => {
    expect(cutReason("b".repeat(31))).toBe(`${"b".repeat(29)}…`);
  });
});
