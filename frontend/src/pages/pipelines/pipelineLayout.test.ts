import { describe, expect, it } from "vitest";
import type { RunStage } from "../../types";
import {
  enclosuresOf,
  HANG_HEIGHT,
  HEADING_HEIGHT,
  layoutHanging,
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

describe("the place of a task run that hangs", () => {
  const box = (s: { x: number; y: number }, h: number) => ({ left: s.x, right: s.x + NODE_WIDTH, top: s.y, bottom: s.y + h });

  type Point = [x: number, y: number];
  /** The points of a path with the commands M, H, V, and C. A curve gives 100 points. */
  const pointsOf = (path: string): Point[] => {
    const points: Point[] = [];
    for (const [, command, rest] of path.matchAll(/([A-Z])([^A-Z]*)/g)) {
      const n = rest.trim().split(" ").map(Number);
      const [x, y] = points[points.length - 1] ?? [0, 0];
      if (command === "M") points.push([n[0], n[1]]);
      else if (command === "H") points.push([n[0], y]);
      else if (command === "V") points.push([x, n[0]]);
      else if (command === "C") {
        const at = (t: number, a: number, b: number, c: number, d: number) =>
          (1 - t) ** 3 * a + 3 * (1 - t) ** 2 * t * b + 3 * (1 - t) * t ** 2 * c + t ** 3 * d;
        for (let i = 1; i <= 100; i++) points.push([at(i / 100, x, n[0], n[2], n[4]), at(i / 100, y, n[1], n[3], n[5])]);
      } else throw new Error(`unknown path command ${command}`);
    }
    return points;
  };
  /** True when two paths have a common point. */
  const meet = (a: Point[], b: Point[]) => {
    const side = (p: Point, q: Point, r: Point) => Math.sign((q[0] - p[0]) * (r[1] - p[1]) - (q[1] - p[1]) * (r[0] - p[0]));
    return a.slice(1).some((a2, i) =>
      b.slice(1).some((b2, j) => side(a[i], a2, b[j]) !== side(a[i], a2, b2) && side(b[j], b2, a[i]) !== side(b[j], b2, a2)),
    );
  };
  /** The dashed lines that meet a connector, as the stage of the line and the key of the connector. */
  const crossings = (layout: PipelineLayout, hangs: { stage: { id: string }; path: string }[]) =>
    hangs.flatMap((h) =>
      layout.edges.filter((e) => meet(pointsOf(h.path), pointsOf(e.path))).map((e) => `${h.stage.id} x ${e.key}`),
    );

  it("puts each one below its column, and covers no other element", () => {
    const layout = lay(
      [
        ...sequence(3),
        stage("11", { parentId: "1" }),
        stage("12", { parentId: "1" }),
        branch("21", "2"),
        branch("22", "2"),
        stage("23", { parentId: "22" }),
      ],
      ["list:1"],
    );
    const { hangs, height } = layoutHanging(layout, new Map(layout.nodes.map((n) => [n.stage.id, 2])));
    expect(hangs).toHaveLength(2 * layout.nodes.length);
    // Only these nodes have no element below them. The heading of the list is below stage 22.
    expect([...new Set(hangs.filter((h) => !h.apart).map((h) => h.stage.id))]).toEqual(["12", "2", "3"]);
    const boxes = [
      ...layout.nodes.map((n) => box(n, NODE_HEIGHT)),
      ...layout.headings.map((h) => box(h, HEADING_HEIGHT)),
      ...hangs.map((h) => box(h, HANG_HEIGHT)),
    ];
    for (const [i, a] of boxes.entries()) {
      expect(a.left).toBeGreaterThanOrEqual(0);
      expect(a.right).toBeLessThanOrEqual(layout.width);
      expect(a.bottom).toBeLessThanOrEqual(height);
      for (const b of boxes.slice(i + 1)) {
        expect(a.left < b.right && b.left < a.right && a.top < b.bottom && b.top < a.bottom).toBe(false);
      }
    }
    expect(crossings(layout, hangs)).toEqual([]);
  });

  it("crosses no connector from the middle one of three branches", () => {
    const layout = lay([...sequence(3), branch("21", "2"), branch("22", "2"), branch("23", "2")]);
    const lowest = layout.nodes.find((n) => n.stage.id === "23")!;
    const { hangs } = layoutHanging(layout, new Map([["22", 2]]));
    expect(hangs.map((h) => [h.stage.id, h.apart])).toEqual([["22", true], ["22", true]]);
    expect(crossings(layout, hangs)).toEqual([]);
    // The first line does not touch the lowest branch, because the task run is not of that stage.
    const [first, second] = hangs.map((h) => pointsOf(h.path));
    expect(first[0][1]).toBeGreaterThan(lowest.y + NODE_HEIGHT);
    expect(first[first.length - 1][1]).toBe(hangs[0].y);
    expect(second.map(([, y]) => y)).toEqual([hangs[0].y + HANG_HEIGHT, hangs[1].y]);
    // The check itself finds a line that goes down on the left of the branches.
    expect(crossings(layout, [{ stage: { id: "22" }, path: `M${lowest.x - 12} 0V${layout.height}` }])).toContain("22 x 2>23");
  });

  it("keeps the height with no task run, and gives no place to a hidden stage", () => {
    const layout = lay([stage("1"), stage("11", { parentId: "1" })]);
    expect(layoutHanging(layout, new Map())).toEqual({ hangs: [], height: layout.height });
    expect(layoutHanging(layout, new Map([["11", 1]]))).toEqual({ hangs: [], height: layout.height });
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
