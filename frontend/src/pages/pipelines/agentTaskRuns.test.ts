import { describe, expect, it } from "vitest";
import { isTaskRunKey, RUN_REFRESH_MS, TASK_REFRESH_MS, pullRequestPollMs, taskRunKeys } from "./agentTaskRuns";
import { createAgentTask, createAgentTaskRun } from "../../test/agentTaskFactories";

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

describe("isTaskRunKey", () => {
  const task = createAgentTask();
  const is = (key: readonly unknown[]) => isTaskRunKey(key, task.tenant, task.name);

  it("matches each key of the task in any namespace", () => {
    expect([taskRunKeys.list(task), taskRunKeys.approvals(task), taskRunKeys.run({ ...task, namespace: "agents-b" }, "r")].map(is))
      .toEqual([true, true, true]);
  });

  it("matches no other task, no other tenant, and no other query", () => {
    expect([
      taskRunKeys.list({ ...task, name: "review" }),
      taskRunKeys.list({ ...task, tenant: "tenant-b" }),
      ["agent-tasks", task.tenant, task.namespace, task.name],
    ].map(is)).toEqual([false, false, false]);
  });
});
