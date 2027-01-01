import { describe, expect, it } from "vitest";
import { createRunTask, createShortRunTask } from "../../test/agentTaskFactories";
import type { RunAgentTask } from "../../types";
import { buildStageTree } from "./stageTree";
import { attemptText, groupTasks, isLiveTask, isShortEntry, liveTaskCounts, resultPreview, stateList, stillRunning, taskMarks, taskName, taskState, taskStateText, waitsForPerson } from "./runTasks";

/** Stage 3 is a parallel branch that holds the stage 4 of the same name, so the tree draws the two as one node. */
const stages = buildStageTree([
  { stageId: "2", name: "Review", status: "SUCCESS" },
  { stageId: "3", name: "Branch: Unit", nodeType: "parallel", status: "SUCCESS" },
  { stageId: "4", name: "Unit", parentId: "3", status: "SUCCESS" },
]).owner;
const task = (stepId: string, over = {}) => createRunTask({ stepId, ...over });

describe("groupTasks", () => {
  it("puts the waiting entries first and keeps the order of the others", () => {
    const { byStage } = groupTasks([task("a"), task("b", { state: "completed" }), task("c", { state: "waiting_approval" })], stages);
    expect(byStage.get("2")?.map((e) => e.stepId)).toEqual(["c", "a", "b"]);
  });

  it("puts the entry of a merged branch on the node that shows it", () => {
    expect([...groupTasks([task("a", { stageId: "3" })], stages).byStage.keys()]).toEqual(["4"]);
  });

  it("keeps an entry with an empty or an unknown stage outside", () => {
    const { byStage, outside } = groupTasks([task("a", { stageId: "" }), task("b", { stageId: "19" })], stages);
    expect(byStage.size).toBe(0);
    expect(outside.map((e) => e.stepId)).toEqual(["a", "b"]);
  });

  it.each([
    ["a missing attempt", { attempt: undefined }],
    ["the attempt 0", { attempt: 0 }],
    ["no step id", { stepId: "" }],
    ["a missing step id", { stepId: undefined }],
  ])("keeps a skipped entry with %s, and lets it hide no other entry", (_, over) => {
    const odd = task("a", { state: "skipped", runId: "odd", ...over });
    const next = task("a", { state: "skipped", runId: "next", ...over, attempt: 2 });
    const ids = (list: RunAgentTask[]) => groupTasks(list, stages).byStage.get("2")?.map((e) => e.runId);
    expect(ids([odd])).toEqual(["odd"]);
    expect(ids([odd, next])).toEqual(["odd", "next"]);
    // The usable attempts of a step still follow the rule beside such an entry.
    const usable = [task("a", { state: "skipped", runId: "first" }), task("a", { attempt: 2, runId: "second" })];
    expect(ids([odd, ...usable])).toEqual(["odd", "second"]);
    expect(ids([...usable, odd])).toEqual(["second", "odd"]);
  });

  it("leaves out a skipped entry only when its own step has a later attempt", () => {
    const entries = [
      task("a", { state: "skipped" }),
      task("b", { state: "skipped" }),
      task("c", { state: "running" }),
      task("a", { attempt: 2, state: "skipped" }),
      task("c", { attempt: 2, state: "running" }),
    ];
    const keys = (list: readonly RunAgentTask[] | undefined) => list?.map((e) => `${e.stepId}${e.attempt}`);
    expect(keys(groupTasks(entries, stages).byStage.get("2"))).toEqual(["b1", "c1", "a2", "c2"]);
    // The order of the list does not decide which attempt is the later one.
    expect(keys(groupTasks([...entries].reverse(), stages).byStage.get("2"))).toEqual(["c2", "a2", "c1", "b1"]);
    expect(keys(groupTasks(entries, new Map()).outside)).toEqual(["b1", "c1", "a2", "c2"]);
  });
});

describe("the text of an entry", () => {
  it("names the state, the skip reason, and the error", () => {
    expect(taskStateText(task("a"))).toBe("Running");
    expect(taskStateText(task("a", { state: "pending" }))).toBe("Starting");
    expect(taskStateText(task("a", { state: "start_lost" }))).toBe("Did not start");
    expect(taskStateText(task("a", { state: "skipped", skipReason: "runs_day" }))).toBe("Skipped: The daily run limit of the task is reached.");
    expect(taskStateText(task("a", { state: "failed", errorCode: "exit_nonzero" }))).toBe("Failed: The command failed.");
  });

  it("counts the entries that have no state line, and names each entry in the text", () => {
    const five = ["a", "b", "c", "d", "e"].map((id) => task(id, { task: id }));
    expect(stateList(taskMarks(five).states)).toEqual(["running", "running", "running"]);
    expect(taskMarks(five)).toMatchObject({
      more: 2,
      text: "5 agent tasks: a Running, b Running, c Running, d Running, e Running",
    });
    expect(taskMarks(undefined)).toEqual({ hasTask: false, states: "", more: 0, text: "" });
  });

  it("keeps an unknown state whole, and takes no inherited name for a label", () => {
    const odd = ["on hold for now", "constructor"].map((state) => task("a", { state }));
    expect(stateList(taskMarks(odd).states)).toEqual(["on hold for now", "constructor"]);
    expect(taskState("constructor")).toEqual({ label: "constructor", tone: "idle" });
    expect(taskStateText(task("a", { state: "failed", errorCode: "toString" }))).toBe("Failed: toString");
    expect(stateList("")).toEqual([]);
  });

  it("names each attempt after the first one", () => {
    expect([1, 2, 10].map((attempt) => attemptText({ attempt }))).toEqual(["", "2, after 1 earlier attempt", "10, after 9 earlier attempts"]);
  });

  it("removes the tenant from a qualified name", () => {
    expect([taskName({ task: "payments/review" }), taskName({ task: "review" })]).toEqual(["review", "review"]);
  });
});

describe("live entries", () => {
  it("counts by waited, not by the start mode, and gives a short entry no count", () => {
    const entries = [
      task("a", { startMode: "started", waited: true }),
      task("b", { waited: false, state: "waiting_approval" }),
      task("c", { state: "completed" }),
      createShortRunTask(),
    ];
    expect(liveTaskCounts(entries)).toEqual({ waited: 1, started: 1, unknown: 1 });
    expect(entries.map(isLiveTask)).toEqual([true, true, false, true]);
    expect(entries.map(isShortEntry)).toEqual([false, false, false, true]);
  });

  it("counts the started task runs that have not ended, by the start mode", () => {
    const started = (state: RunAgentTask["state"], over: Partial<RunAgentTask> = {}) =>
      task("a", { startMode: "started", waited: false, state, ...over });
    expect(stillRunning([started("running"), started("waiting_approval"), started("running", { waited: true })])).toBe(3);
    expect(stillRunning([started("completed"), started("cancelled"), task("b"), createShortRunTask()])).toBe(0);
  });

  it("waits for a person only with a waited entry", () => {
    const state = "waiting_approval";
    expect(waitsForPerson([task("a", { state })])).toBe(true);
    expect(waitsForPerson([task("a", { state, waited: false }), createShortRunTask({ state }), task("b")])).toBe(false);
  });
});

describe("resultPreview", () => {
  it("cuts a map at 12 keys and each value at 200 characters", () => {
    const value = Object.fromEntries(Array.from({ length: 20 }, (_, i) => [`k${i}`, i === 3 ? "x".repeat(500) : i]));
    const p = resultPreview(value);
    if (p.kind !== "map") throw new Error(p.kind);
    expect(p.rows.map(([k]) => k)).toEqual(Array.from({ length: 12 }, (_, i) => `k${i}`));
    expect(p.rows[3][1]).toBe(`${"x".repeat(200)}…`);
    expect(p.more).toBe(8);
  });

  it("keeps a value of 200 characters whole", () => {
    expect(resultPreview("y".repeat(200))).toEqual({ kind: "value", text: "y".repeat(200) });
  });

  it("shows a list, a nested value, and null", () => {
    expect(resultPreview([1, { a: 1 }])).toEqual({ kind: "list", items: ["1", '{"a":1}'], more: 0 });
    expect(resultPreview(null)).toEqual({ kind: "value", text: "null" });
    expect(resultPreview(false)).toEqual({ kind: "value", text: "false" });
  });
});
