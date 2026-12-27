import { describe, expect, it, vi } from "vitest";
import { act, renderHook } from "@testing-library/react";
import type { RunStage } from "../../types";
import { describeStageStatus } from "./stageStatus";
import { buildStageTree, fallbackStage, railItems, timeSpan, useStageTree, type StageFrameEvent } from "./stageTree";

const T0 = Date.parse("2026-01-01T00:00:00Z");
const at = (sec: number) => new Date(T0 + sec * 1000).toISOString();
const stage = (stageId: string, over: Partial<RunStage> = {}): RunStage => ({
  stageId,
  name: `S${stageId}`,
  status: "SUCCESS",
  ...over,
});
const names = (stages: RunStage[]) => buildStageTree(stages).flat.map((f) => `${"-".repeat(f.depth)}${f.node.name}`);

describe("describeStageStatus", () => {
  it.each([
    ["SUCCESS", "Passed"],
    ["UNSTABLE", "Unstable"],
    ["FAILURE", "Failed"],
    ["ABORTED", "Aborted"],
    ["NOT_EXECUTED", "Not executed"],
    ["IN_PROGRESS", "Running"],
    ["", "Queued"],
    ["A_NEW_CODE", "A_NEW_CODE"],
  ])("labels %s as %s", (status, label) => {
    expect(describeStageStatus(status).label).toBe(label);
  });

  it("gives each result its own shape, so the colour is never the only signal", () => {
    const icons = ["SUCCESS", "UNSTABLE", "FAILURE", "ABORTED", "NOT_EXECUTED", "IN_PROGRESS"].map(
      (s) => describeStageStatus(s).icon,
    );
    expect(new Set(icons).size).toBe(icons.length);
  });
});

describe("buildStageTree", () => {
  it("orders stages by start time, then by number, and puts unstarted stages last", () => {
    expect(
      names([
        stage("9"),
        stage("20", { startedAt: "2026-01-01T00:00:01.5Z" }),
        stage("10", { startedAt: at(1) }),
        stage("7", { startedAt: at(1) }),
      ]),
    ).toEqual(["S7", "S10", "S20", "S9"]);
  });

  it("shows a parallel branch and its one stage of the same name as one node", () => {
    const tree = buildStageTree([
      stage("1", { name: "Tests" }),
      stage("2", { name: "Branch: Go", parentId: "1", nodeType: "parallel" }),
      stage("3", { name: "Go", parentId: "2", error: "exit code 1\nmore" }),
      stage("4", { name: "Branch: Web", parentId: "1", nodeType: "parallel" }),
      stage("5", { name: "Lint", parentId: "4" }),
    ]);
    expect(tree.flat.map((f) => `${"-".repeat(f.depth)}${f.node.name}`)).toEqual(["Tests", "-Go", "-Web", "--Lint"]);
    // A line of the merged stage still finds its node.
    expect(tree.owner.get("3")).toBe(tree.owner.get("2"));
    expect(tree.owner.get("3")?.reason).toBe("exit code 1");
  });

  it("states a reason on the deepest stage only", () => {
    const tree = buildStageTree([
      stage("1", { status: "FAILURE", error: "exit code 1" }),
      stage("2", { status: "FAILURE", error: "exit code 1", parentId: "1" }),
    ]);
    expect(tree.flat.map((f) => f.node.reason)).toEqual([undefined, "exit code 1"]);
  });

  it("shows a stage whose parent is not in the list at the top level", () => {
    expect(names([stage("2", { parentId: "1" })])).toEqual(["S2"]);
  });

  it("reads the time of a stage, and shows none where the record holds none", () => {
    const ms = (over: Partial<RunStage>, now?: number) => buildStageTree([stage("1", over)], now).nodes[0].durationMs;
    expect(ms({ startedAt: at(0), endedAt: at(9), durationMs: 4000 })).toBe(4000);
    // A stage that the completion of the run closed has an end and no duration.
    expect(ms({ status: "ABORTED", startedAt: at(0), endedAt: at(9) })).toBe(9000);
    expect(ms({ startedAt: at(0) })).toBeUndefined();
    expect(ms({ status: "NOT_EXECUTED", startedAt: at(0), endedAt: at(0), durationMs: 1 })).toBeUndefined();
    expect(ms({ status: "IN_PROGRESS", startedAt: at(0) }, T0 + 5000)).toBe(5000);
    // A live frame carries no start time, and a finished run has no clock.
    expect(ms({ status: "IN_PROGRESS" }, T0)).toBeUndefined();
    expect(ms({ status: "IN_PROGRESS", startedAt: at(0) })).toBeUndefined();
  });
});

describe("a merged branch", () => {
  it("keeps the facts of its stage, and gives it no error of the branch", () => {
    const { nodes } = buildStageTree([
      { stageId: "11", name: "Branch: Unit", status: "FAILURE", nodeType: "parallel", error: "an earlier failure" },
      { stageId: "13", name: "Unit", status: "NOT_EXECUTED", parentId: "11" },
    ]);
    expect(nodes).toHaveLength(1);
    expect(nodes[0]).toMatchObject({ id: "13", code: "NOT_EXECUTED", error: undefined, reason: undefined });
  });
});

describe("fallbackStage", () => {
  it("names the last running stage, else the first stage", () => {
    const pick = (stages: RunStage[]) => fallbackStage(buildStageTree(stages).flat)?.id;
    expect(pick([stage("1"), stage("2", { status: "IN_PROGRESS" }), stage("3", { status: "IN_PROGRESS", parentId: "2" })])).toBe("3");
    expect(pick([stage("1"), stage("2", { status: "FAILURE" })])).toBe("1");
    expect(pick([])).toBeUndefined();
  });
});

describe("timeSpan", () => {
  it("covers every stage that holds a time", () => {
    const { nodes } = buildStageTree([
      stage("1", { startedAt: at(2), durationMs: 3000 }),
      stage("2", { startedAt: at(4), durationMs: 6000 }),
      stage("3"),
    ]);
    expect(timeSpan(nodes)).toEqual({ start: T0 + 2000, duration: 8000 });
    expect(timeSpan([nodes[2]])).toBeUndefined();
  });
});

describe("railItems", () => {
  const run = (statuses: string[]) => buildStageTree(statuses.map((status, i) => stage(String(i + 1), { status }))).nodes;
  const show = (statuses: string[], opened: string[] = []) =>
    railItems(run(statuses), new Set(opened)).map((i) =>
      i.kind === "fold" ? `[${i.stages.length}${i.open ? " open" : ""}]` : i.flat.node.id,
    );
  const ok = (n: number) => Array<string>(n).fill("SUCCESS");

  it("folds neighbours of one kind in a long run, and keeps a short group and other states as rows", () => {
    expect(show([...ok(5), "UNSTABLE", ...ok(2), "FAILURE", ...Array<string>(4).fill("NOT_EXECUTED")])).toEqual([
      "[5]", "6", "7", "8", "9", "[4]",
    ]);
  });

  it("folds nothing in a run with twelve stages", () => {
    expect(show(ok(12))).toHaveLength(12);
  });

  it("keeps the heading of an open group and shows its stages", () => {
    expect(show(ok(13), ["1"]).slice(0, 3)).toEqual(["[13 open]", "1", "2"]);
  });

  it("does not fold a passed stage that holds a stage with another status", () => {
    const stages = ok(13).map((status, i) => stage(String(i + 1), { status }));
    const { nodes } = buildStageTree([...stages, stage("99", { status: "UNSTABLE", parentId: "7" })]);
    expect(railItems(nodes, new Set()).map((i) => i.kind)).toEqual(["fold", "stage", "stage", "fold"]);
  });
});

describe("useStageTree", () => {
  const live = (stageId: string, status: string): StageFrameEvent => ({
    type: "stage",
    data: { stageId, name: `S${stageId}`, status, startOffset: 0, startLine: 0 },
  });
  const setup = (frames: StageFrameEvent[], terminal = false, stages: RunStage[] = [stage("1", { status: "IN_PROGRESS" })]) =>
    renderHook((p) => useStageTree(p.stages, p.frames, p.version, p.terminal), {
      initialProps: { stages, frames, version: 0, terminal },
    });
  const labels = (r: ReturnType<typeof setup>) => r.result.current.flat.map((f) => `${f.node.id} ${f.node.status.label}`);

  it("applies every stage frame of a burst that arrives after it mounts", () => {
    const stages = [stage("1", { status: "IN_PROGRESS" })];
    const frames = [live("1", "FAILURE")];
    const r = setup(frames, false, stages);
    expect(labels(r)).toEqual(["1 Running"]);
    frames.push(live("1", "SUCCESS"), live("2", "IN_PROGRESS"), { type: "line", data: {} });
    r.rerender({ stages, frames, version: 3, terminal: false });
    expect(labels(r)).toEqual(["1 Passed", "2 Running"]);
  });

  it("reads every frame of a swapped list", () => {
    const stages: RunStage[] = [];
    const r = setup([live("8", "SUCCESS"), live("9", "SUCCESS")], false, stages);
    r.rerender({ stages, frames: [live("1", "SUCCESS")], version: 1, terminal: false });
    expect(labels(r)).toEqual(["1 Passed"]);
  });

  it("applies no frame once the run is terminal, and a new record replaces the merge", () => {
    const stages = [stage("1")];
    const r = setup([], true, stages);
    r.rerender({ stages, frames: [live("1", "FAILURE")], version: 1, terminal: true });
    expect(labels(r)).toEqual(["1 Passed"]);
    r.rerender({ stages: [stage("5")], frames: [], version: 0, terminal: true });
    expect(labels(r)).toEqual(["5 Passed"]);
  });

  it("counts the time of a running stage", () => {
    vi.useFakeTimers({ now: T0 + 5000 });
    try {
      const r = setup([], false, [stage("1", { status: "IN_PROGRESS", startedAt: at(0) })]);
      expect(r.result.current.nodes[0].durationMs).toBe(5000);
      act(() => vi.advanceTimersByTime(2000));
      expect(r.result.current.nodes[0].durationMs).toBe(7000);
    } finally {
      vi.useRealTimers();
    }
  });
});
