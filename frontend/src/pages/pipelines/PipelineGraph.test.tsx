import { Profiler } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@testing-library/react";
import { createRunTask } from "../../test/agentTaskFactories";
import type { RunAgentTask, RunStage } from "../../types";
import { PipelineGraph } from "./PipelineGraph";
import { layoutPipeline, NODE_WIDTH, type GraphMark } from "./pipelineLayout";
import { groupTasks } from "./runTasks";
import { buildStageTree } from "./stageTree";

// The body of GraphNode renders the icon of its status. A Profiler in the icon
// therefore counts the renders of the nodes. A Profiler around a memo node also
// reports a node that did not render.
const renders = vi.fn();
vi.mock("./stageStatus", async () => {
  const actual = await vi.importActual<typeof import("./stageStatus")>("./stageStatus");
  const Probe = ({ status, x, y, size }: { status: string; x: number; y: number; size: number }) => {
    const { icon: Icon } = actual.describeStageStatus(status);
    return (
      <Profiler id={status} onRender={renders}>
        <Icon x={x} y={y} size={size} />
      </Profiler>
    );
  };
  const probes = new Map<string, unknown>();
  return {
    ...actual,
    describeStageStatus: (status: string) => {
      if (!probes.has(status)) {
        probes.set(status, (props: { x: number; y: number; size: number }) => <Probe status={status} {...props} />);
      }
      return { ...actual.describeStageStatus(status), icon: probes.get(status) };
    },
  };
});

const T0 = Date.parse("2026-01-01T00:00:00Z");
const sequence = (count: number): RunStage[] =>
  Array.from({ length: count }, (_, i) => ({
    stageId: String(i + 1),
    name: `S${i + 1}`,
    status: "SUCCESS",
    startedAt: new Date(T0 + i * 1000).toISOString(),
    durationMs: 1000,
  }));

const onSelect = vi.fn();
const onToggle = vi.fn();
const graph = (stages: RunStage[], marked?: GraphMark, agentTasks: RunAgentTask[] = []) => (
  <PipelineGraph
    layout={layoutPipeline(buildStageTree(stages), new Set())}
    tasks={groupTasks(agentTasks, buildStageTree(stages).owner)}
    hidden={new Map()}
    panelOf={undefined}
    marked={marked}
    onSelect={onSelect}
    onToggle={onToggle}
  />
);
const nodes = () => Array.from(document.querySelectorAll<SVGAElement>("svg a"));
const node = (id: string) => nodes().find((n) => n.dataset.key === id)!;

beforeEach(() => vi.clearAllMocks());
afterEach(() => vi.unstubAllGlobals());

describe("graph nodes", () => {
  it("A failed node shows its reason", () => {
    const error = "script returned exit code 1 in the integration tests";
    render(graph([{ stageId: "4", name: "Test", status: "FAILURE", durationMs: 90_000, error: `${error}\n\tat x` }]));
    const link = screen.getByRole("link", { name: `Test: Failed, 1m 30s. ${error}` });
    expect(link).toHaveAttribute("href", "#stage-4");
    const texts = Array.from(link.querySelectorAll("[class*=name], text")).map((t) => t.textContent);
    expect(texts).toEqual(["Test", "Failed · 1m 30s", "script returned exit code 1 i…"]);
    expect(link.querySelector(".lucide-x")).not.toBeNull();
    expect(link.querySelector("title")).toHaveTextContent(error);
  });

  it("shows the error on a parent whose nested stage repeats it", () => {
    render(
      graph([
        { stageId: "1", name: "Test", status: "FAILURE", error: "exit code 1" },
        { stageId: "2", name: "Unit", status: "FAILURE", error: "exit code 1", parentId: "1" },
      ]),
    );
    expect(node("1").querySelectorAll("text")[1]).toHaveTextContent("exit code 1");
  });

  it("shows a name of 22 characters whole, and cuts a name of 23", () => {
    const names = ["a".repeat(22), "b".repeat(23)];
    render(graph(sequence(2).map((s, i) => ({ ...s, name: names[i] }))));
    expect(node("1").querySelector("[class*=name]")).toHaveTextContent(names[0]);
    // HTML text gets an ellipsis from the browser when 22 wide letters do not fit.
    expect(node("1").querySelector("[class*=name]")).toBeInstanceOf(HTMLElement);
    expect(node("2").querySelector("[class*=name]")).toHaveTextContent(`${"b".repeat(21)}…`);
    expect(node("2").querySelector("title")).toHaveTextContent(names[1]);
    expect(node("2").getAttribute("aria-label")).toContain(names[1]);
  });

  it("draws a success connector into a completed stage only, and a ring on a running stage only", () => {
    const states = ["SUCCESS", "FAILURE", "IN_PROGRESS", "PAUSED", "NOT_EXECUTED", "", "NOT_BUILT"];
    render(graph(sequence(7).map((s, i) => ({ ...s, status: states[i] }))));
    const edges = Array.from(document.querySelectorAll('path[class*="edge"]')).map((p) =>
      /edgeDone/.test(p.getAttribute("class")!) ? "done" : /edgeOpen/.test(p.getAttribute("class")!) ? "open" : "",
    );
    expect(edges).toEqual(["done", "open", "open", "open", "open", "open"]);
    expect(nodes().map((n) => !!n.querySelector('[class*="ring"]'))).toEqual([false, false, true, false, false, false, false]);
  });

  it("selects a node from its link, and sends the key of a heading", () => {
    render(
      graph([
        ...sequence(1),
        { stageId: "5", name: "Unit", status: "SUCCESS", parentId: "1" },
      ]),
    );
    fireEvent.click(node("1").querySelector("text")!);
    expect(onSelect.mock.calls).toEqual([["1"]]);
    const heading = screen.getByRole("button", { name: "Stages in S1, 1 stage" });
    expect(heading).toHaveAttribute("aria-expanded", "false");
    fireEvent.click(heading);
    expect(onToggle.mock.calls).toEqual([["list:1"]]);
    expect(onSelect).toHaveBeenCalledTimes(1);
  });

  it("One stage changes in a large graph", () => {
    const stages = sequence(500);
    const { rerender } = render(graph(stages, { key: "1" }));
    expect(renders).toHaveBeenCalledTimes(500);
    renders.mockClear();
    const changed = stages.map((s) => (s.stageId === "250" ? { ...s, status: "FAILURE" } : { ...s }));
    rerender(graph(changed, { key: "1" }));
    expect(renders.mock.calls.map((c) => c[0])).toEqual(["FAILURE"]);
  });

  it("a change of one entry renders one node", () => {
    const stages = sequence(500);
    const tasks = (state: RunAgentTask["state"]) => [
      createRunTask({ stepId: "a", stageId: "7" }),
      createRunTask({ stepId: "b", stageId: "250", state }),
    ];
    const { rerender } = render(graph(stages, { key: "1" }, tasks("running")));
    renders.mockClear();
    rerender(graph(stages, { key: "1" }, tasks("completed")));
    expect(renders).toHaveBeenCalledTimes(1);
    expect(node("250")).toHaveTextContent("Completed");
  });

  it("A sequence of 1000 stages", () => {
    render(graph(sequence(1000)));
    const all = nodes();
    expect(all).toHaveLength(1000);
    expect(all.every((n, i) => n.getAttribute("href") === `#stage-${i + 1}` && !n.hasAttribute("tabindex"))).toBe(true);
  });
});

describe("log and mark", () => {
  it("The marked node comes into view", () => {
    const scrollIntoView = vi.fn();
    const original = Element.prototype.scrollIntoView;
    Element.prototype.scrollIntoView = scrollIntoView;
    const windowScroll = vi.spyOn(window, "scrollTo").mockImplementation(() => {});
    const width = vi.spyOn(Element.prototype, "clientWidth", "get").mockReturnValue(600);
    try {
      const stages = sequence(10);
      const { rerender, container } = render(graph(stages, { key: "1" }));
      const box = container.firstElementChild as HTMLElement;
      const x = (id: string) => layoutPipeline(buildStageTree(stages), new Set()).nodes.find((n) => n.stage.id === id)!.x;
      expect(box.scrollLeft).toBe(0);

      rerender(graph(stages, { key: "8" }));
      expect(node("8")).toHaveAttribute("aria-current", "true");
      expect(document.querySelectorAll("[aria-current]")).toHaveLength(1);
      expect(box.scrollLeft).toBeLessThanOrEqual(x("8"));
      expect(box.scrollLeft + 600).toBeGreaterThanOrEqual(x("8") + NODE_WIDTH);

      // A node that is in view moves nothing, and an earlier node moves it back.
      const before = box.scrollLeft;
      rerender(graph(stages, { key: "7" }));
      expect(box.scrollLeft).toBe(before);
      rerender(graph(stages, { key: "2" }));
      expect(box.scrollLeft).toBeLessThanOrEqual(x("2"));

      // The user keeps a position of their own until the mark moves.
      box.scrollLeft = 900;
      rerender(graph([...stages], { key: "2" }));
      expect(box.scrollLeft).toBe(900);
      expect(scrollIntoView).not.toHaveBeenCalled();
      expect(windowScroll).not.toHaveBeenCalled();
    } finally {
      Element.prototype.scrollIntoView = original;
      width.mockRestore();
      windowScroll.mockRestore();
    }
  });
});
