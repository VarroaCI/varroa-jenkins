import { describe, expect, it } from "vitest";
import { RUN_REFRESH_MS, TASK_REFRESH_MS, pullRequestPollMs } from "./agentTaskRuns";
import { createAgentTaskRun } from "../../test/agentTaskFactories";

describe("pullRequestPollMs", () => {
  it("reads at the fast interval while a row is live and the detail names no active run", () => {
    const rows = { items: [createAgentTaskRun({ state: "running", endedAt: null })] };
    expect(pullRequestPollMs(rows, undefined, null, 0)).toBe(RUN_REFRESH_MS);
  });

  it("reads at the slow interval with no live row, no active run, and no start", () => {
    const rows = { items: [createAgentTaskRun({ state: "completed" })] };
    expect(pullRequestPollMs(rows, undefined, null, 0)).toBe(TASK_REFRESH_MS);
  });
});
