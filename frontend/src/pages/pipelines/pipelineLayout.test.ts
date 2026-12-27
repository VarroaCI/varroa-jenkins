import { describe, expect, it } from "vitest";
import type { RunStage } from "../../types";
import {
  enclosuresOf,
  layoutPipeline,
  markOf,
  NODE_HEIGHT,
  NODE_WIDTH,
  openWith,
  RING,
  type PipelineLayout,
} from "./pipelineLayout";
import { buildStageTree } from "./stageTree";

const T0 = Date.parse("2026-01-01T00:00:00Z");
const NONE = new Set<string>();
const stage = (stageId: string, over: Partial<RunStage> = {}): RunStage => ({
  stageId,
  name: `S${stageId}`,
  status: "SUCCESS",
  startedAt: new Date(T0 + Number(stageId) * 1000).toISOString(),
  ...over,
});
const branch = (stageId: string, parentId: string, over: Partial<RunStage> = {}) =>
  stage(stageId, { parentId, nodeType: "parallel", ...over });
const lay = (stages: RunStage[], open: Iterable<string> = []) => layoutPipeline(buildStageTree(stages), new Set(open));
const ids = (l: PipelineLayout) => l.nodes.map((n) => n.stage.id);
const at = (l: PipelineLayout, id: string) => l.nodes.find((n) => n.stage.id === id)!;

/** A run of trunk stages, with the ids first to first + count - 1. */
const sequence = (count: number, first = 1) => Array.from({ length: count }, (_, i) => stage(String(first + i)));

function expectInside(l: PipelineLayout) {
  for (const { x, y } of l.nodes) {
    expect(x - RING).toBeGreaterThanOrEqual(0);
    expect(y - RING).toBeGreaterThanOrEqual(0);
    expect(x + NODE_WIDTH + RING).toBeLessThanOrEqual(l.width);
    expect(y + NODE_HEIGHT + RING).toBeLessThanOrEqual(l.height);
  }
}

describe("layout", () => {
  it("A parallel block stacks its branches", () => {
    const l = lay([stage("1"), branch("2", "1"), branch("3", "1"), branch("4", "1"), stage("5")]);
    expect(ids(l)).toEqual(["1", "2", "3", "4", "5"]);
    const xs = ["2", "3", "4"].map((id) => at(l, id).x);
    expect(new Set(xs).size).toBe(1);
    expect(xs[0]).toBeGreaterThan(at(l, "1").x + NODE_WIDTH);
    expect(at(l, "5").x).toBeGreaterThan(xs[0] + NODE_WIDTH);
    expect(at(l, "2").y).toBeLessThan(at(l, "3").y);
    expect(at(l, "3").y).toBeLessThan(at(l, "4").y);
    // The trunk runs through the middle branch.
    expect([at(l, "1").y, at(l, "5").y]).toEqual([at(l, "3").y, at(l, "3").y]);
    expect(l.edges.map((e) => e.key)).toEqual(["1>2", "1>3", "1>4", "2>5", "3>5", "4>5"]);
    expect(l.headings).toEqual([]);
  });

  it("orders branches with one start time by their stage id", () => {
    const startedAt = new Date(T0).toISOString();
    const l = lay([stage("1"), ...["10", "9", "11"].map((id) => branch(id, "1", { startedAt }))]);
    expect(ids(l)).toEqual(["1", "9", "10", "11"]);
  });

  it("A nested stage renders under its parent heading", () => {
    const stages = [
      stage("1"),
      branch("2", "1", { name: "Branch: Go" }),
      stage("3", { parentId: "2" }),
      stage("4", { parentId: "3" }),
      branch("5", "1"),
    ];
    const closed = lay(stages);
    expect(ids(closed)).toEqual(["1", "2", "5"]);
    expect(closed.headings.map((h) => [h.key, h.parent.name, h.count, h.open])).toEqual([["list:2", "Go", 2, false]]);

    const l = lay(stages, ["list:2", "list:3"]);
    expect(ids(l)).toEqual(["1", "2", "3", "4", "5"]);
    expect(l.headings.map((h) => h.key)).toEqual(["list:2", "list:3"]);
    expect(l.headings[0].y).toBeGreaterThanOrEqual(at(l, "2").y + NODE_HEIGHT);
    expect(at(l, "3").y).toBeGreaterThan(l.headings[0].y);
    expect(at(l, "3").x).toBeGreaterThan(at(l, "2").x);
    expect(at(l, "4").x).toBeGreaterThan(at(l, "3").x);
    // The list pushes the next branch down, and no connector enters the list.
    expect(at(l, "5").y).toBeGreaterThan(at(l, "4").y + NODE_HEIGHT);
    expect(l.edges.map((e) => e.key)).toEqual(["1>2", "1>5"]);
    expectInside(l);
  });

  it("puts a nested stage that is no branch in a list below its trunk stage", () => {
    const l = lay([stage("1"), stage("2", { parentId: "1" }), stage("3")], ["list:1"]);
    expect(ids(l)).toEqual(["1", "2", "3"]);
    expect(at(l, "2").y).toBeGreaterThan(at(l, "1").y);
    expect(l.edges.map((e) => e.key)).toEqual(["1>3"]);
  });

  it("A tall bundle stays inside the drawing", () => {
    const l = lay([stage("1"), ...["2", "3", "4", "5", "6", "7", "8"].map((id) => branch(id, "1", { status: "IN_PROGRESS" }))]);
    expectInside(l);
    expect(at(l, "5").y + NODE_HEIGHT / 2).toBe(l.height / 2);
  });

  it("A declarative branch and its stage are one node", () => {
    const tree = buildStageTree([
      stage("1"),
      branch("11", "1", { name: "Branch: Unit" }),
      stage("13", { name: "Unit", parentId: "11" }),
    ]);
    expect(ids(layoutPipeline(tree, NONE))).toEqual(["1", "13"]);
    expect(tree.owner.get("11")).toBe(tree.owner.get("13"));
    expect(tree.owner.get("11")?.id).toBe("13");
  });

  it("keeps two rows for a branch with two inner stages, and for an inner stage with another name", () => {
    const l = lay([
      stage("1"),
      branch("2", "1", { name: "Branch: Go" }),
      stage("3", { name: "Go", parentId: "2" }),
      stage("4", { name: "Vet", parentId: "2" }),
      branch("5", "1", { name: "Branch: Web" }),
      stage("6", { name: "Lint", parentId: "5" }),
    ]);
    expect(ids(l)).toEqual(["1", "2", "5"]);
    expect(l.headings.map((h) => h.count)).toEqual([2, 1]);
  });

  it("A long sequence has no fold", () => {
    const l = lay(sequence(30));
    expect(l.nodes).toHaveLength(30);
    expect(l.headings).toEqual([]);
    expect(new Set(l.nodes.map((n) => n.y)).size).toBe(1);
  });

  it("draws the trunk alone above 200 stages, with the open bundle", () => {
    const stages = [...sequence(198), branch("301", "7"), branch("302", "7")];
    const small = lay(stages);
    expect([small.trunkOnly, small.nodes.length, small.headings.length]).toEqual([false, 200, 0]);

    stages.push(branch("303", "9"));
    const large = lay(stages);
    expect([large.trunkOnly, large.nodes.length]).toEqual([true, 198]);
    expect(large.headings.map((h) => [h.key, h.bundle, h.count])).toEqual([
      ["bundle:7", true, 2],
      ["bundle:9", true, 1],
    ]);
    expect(lay(stages, ["bundle:7"]).nodes).toHaveLength(200);
  });

  it("lays out 1000 stages in less than 50 ms", () => {
    const stages = sequence(1000).map((s, i) =>
      i % 10 < 3 ? s : { ...s, parentId: String(i - (i % 10) + 1), nodeType: i % 10 < 8 ? "parallel" : "stage" },
    );
    const tree = buildStageTree(stages);
    layoutPipeline(tree, NONE);
    // The clock is monotonic, and the best of five runs leaves out the load of the machine.
    const times = Array.from({ length: 5 }, () => {
      const start = performance.now();
      layoutPipeline(tree, NONE);
      return performance.now() - start;
    });
    expect(Math.min(...times)).toBeLessThan(50);
  });

  it("answers an empty drawing for a run with no stage", () => {
    expect(lay([])).toMatchObject({ nodes: [], edges: [], headings: [], width: 0, height: 0 });
  });
});

describe("the mark of a hidden stage", () => {
  const stages = [...sequence(200), branch("301", "7"), stage("302", { parentId: "301" }), branch("303", "9")];
  const tree = buildStageTree(stages);
  const hidden = tree.owner.get("302");
  const around = enclosuresOf(tree, hidden);

  it("names each bundle and list around a stage, the outermost first", () => {
    expect(around.map((e) => e.key)).toEqual(["bundle:7", "list:301"]);
    expect(enclosuresOf(tree, tree.owner.get("7"))).toEqual([]);
    // A small run has no closed bundle.
    const small = buildStageTree(stages.slice(150));
    expect(enclosuresOf(small, small.owner.get("303"))).toEqual([]);
  });

  it("gives the mark to the trunk node of a closed bundle, then to the heading of a closed list", () => {
    expect(markOf(around, NONE, hidden)).toEqual({ key: "7", shown: "S302" });
    expect(markOf(around, new Set(["bundle:7"]), hidden)).toEqual({ key: "list:301", shown: "S302" });
    expect(markOf(around, new Set(["bundle:7", "list:301"]), hidden)).toEqual({ key: "302" });
    expect(markOf([], NONE, undefined)).toBeUndefined();
  });

  it("keeps one bundle open", () => {
    expect([...openWith(new Set(["bundle:7", "list:301"]), ["bundle:9"])]).toEqual(["list:301", "bundle:9"]);
  });
});
