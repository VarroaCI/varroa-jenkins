import fs from "fs";
import path from "path";
import { Profiler } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@testing-library/react";
import { createRunTask, createShortRunTask } from "../../test/agentTaskFactories";
import { stubFrameWidth } from "../../test/frameWidth";
import { renderTaskCard, taskStage } from "../../test/taskCard";
import type { RunAgentTask, RunStage } from "../../types";
import { PipelineGraph } from "./PipelineGraph";
import { layoutPipeline, NODE_HEIGHT, NODE_WIDTH, type GraphMark } from "./pipelineLayout";
import { groupTasks } from "./runTasks";
import frameStyles from "./StageFrame.module.css";
import { buildStageTree } from "./stageTree";

/** The declarations of the rule with this selector in a style sheet of this folder. */
const rule = (sheet: string, selector: string) => {
  const css = fs.readFileSync(path.join(__dirname, `${sheet}.module.css`), "utf-8");
  return css.split(`\n${selector} {`)[1]?.split("}")[0];
};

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
    hanging={new Map()}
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

describe("started task runs", () => {
  const STAGES = [taskStage("1", "Build"), taskStage("2", "Review"), taskStage("3", "Ship")];
  const started = (stepId: string, over: Partial<RunAgentTask> = {}) =>
    createRunTask({ stepId, task: stepId, startMode: "started", waited: false, ...over });
  const hangs = () => Array.from(document.querySelectorAll<HTMLElement | SVGElement>("nav [data-hang]"));
  /** The visible text of each task run that hangs. The title of the graph form is a tooltip. */
  const texts = () =>
    hangs().map((h) => Array.from(h.querySelectorAll("[class*=hangTask], [class*=hangTask] + *")).map((t) => t.textContent));
  const stageLink = (name: string) => screen.getByRole("link", { name: new RegExp(`^${name}: `) });
  /** The state lines in the node or in the row of a stage. The title of a node is a tooltip. */
  const lines = (name: string) =>
    Array.from(stageLink(name).querySelectorAll("[data-task-line], [class*=taskStates] > span")).map((l) => l.textContent);
  const taskMark = (name: string) => stageLink(name).querySelector(".lucide-bot");

  describe.each([900, 400])("in a frame of %i pixels", (width) => {
    beforeEach(() => stubFrameWidth(width));

    it("A task run outlives its build", () => {
      renderTaskCard(STAGES, [started("notes")]);
      expect(texts()).toEqual([["notes", "Running"]]);
      expect(stageLink("Review")).not.toContainElement(hangs()[0]);
      // The dashed line is a path in the graph, and the border of a pseudo-element in the list.
      if (width === 900) {
        const [line, box] = ["path[class*=hangLine]", "rect[class*=hangBox]"].map((s) => hangs()[0].querySelector(s)!);
        const nodeTop = Number(/ ([\d.]+)\)$/.exec(stageLink("Review").parentElement!.getAttribute("transform")!)![1]);
        const [from, to] = /^M[\d.]+ ([\d.]+)V([\d.]+)$/.exec(line.getAttribute("d")!)!.slice(1).map(Number);
        expect(from).toBe(nodeTop + NODE_HEIGHT);
        // The stroke of the box is inside its edge by one pixel.
        expect(to).toBe(Number(box.getAttribute("y")) - 1);
        expect(to).toBeGreaterThan(from);
        expect(rule("PipelineGraph", ".hangLine,\n.hangBox")).toMatch(/stroke-dasharray: \d/);
      } else {
        expect(hangs()[0]).toHaveClass(frameStyles.hang);
        expect(rule("StageFrame", ".hang::before")).toMatch(/content: "";[^]*border: [\d.]+px dashed currentColor;/);
      }
      // The stage keeps its passed mark and its task mark. Only the box shows the state.
      expect(stageLink("Review").querySelector(".lucide-check")).not.toBeNull();
      expect(taskMark("Review")).not.toBeNull();
      expect(stageLink("Review")).toHaveAttribute("aria-expanded", "false");
      expect(lines("Review")).toEqual([]);
      expect(stageLink("Review")).toHaveAccessibleName(/^Review: Passed, 1s\. 1 agent task: notes Running$/);
    });

    it("The late task run ends", () => {
      const { update } = renderTaskCard(STAGES, [started("notes")]);
      update({ agentTasks: [started("notes", { state: "completed" })] });
      expect(texts()).toEqual([["notes", "Completed"]]);
      expect(lines("Review")).toEqual([]);
    });

    it("A waited task run does not hang", () => {
      renderTaskCard(STAGES, [createRunTask(), createShortRunTask({ stepId: "short" })]);
      expect(hangs()).toEqual([]);
      expect(lines("Review")).toEqual(["Running", "Running"]);
    });

    it("the other task runs of the stage keep their state lines", () => {
      renderTaskCard(STAGES, [
        started("late", { state: "waiting_approval" }),
        ...["a", "b", "c", "d"].map((stepId) => createRunTask({ stepId, state: "completed" })),
      ]);
      expect(texts()).toEqual([["late", "Waiting for approval"]]);
      expect(lines("Review").filter((l) => l !== "+1 more")).toEqual(["Completed", "Completed", "Completed"]);
      expect(stageLink("Review")).toHaveTextContent("+1 more");
      expect(stageLink("Review")).toHaveAccessibleName(/5 agent tasks: late Waiting for approval, /);
    });

    it("A joined task run keeps its start mode", () => {
      renderTaskCard(STAGES, [started("notes", { waited: true })]);
      expect(texts()).toEqual([["notes", "Running"]]);
    });

    it("a task run hangs only after the build ends", () => {
      const { update } = renderTaskCard(STAGES, [started("notes")], { terminal: false });
      expect(hangs()).toEqual([]);
      expect(lines("Review")).toEqual(["Running"]);
      update({ terminal: true });
      expect(hangs()).toHaveLength(1);
      expect(lines("Review")).toEqual([]);
    });

    it("a click on a task run that hangs selects its stage", () => {
      const { onSelect } = renderTaskCard(STAGES, [started("notes")]);
      fireEvent.click(hangs()[0].querySelector("[class*=hangTask]")!);
      expect(onSelect.mock.calls).toEqual([["2"]]);
      expect(screen.getByRole("region", { name: "Agent tasks in Review" })).toBeInTheDocument();
    });
  });

  it("the drawing gets higher, and no node and no connector moves", () => {
    stubFrameWidth(900);
    const branches = [
      ...STAGES,
      taskStage("4", "Unit", { parentId: "2", nodeType: "parallel" }),
      taskStage("5", "Lint", { parentId: "2", nodeType: "parallel" }),
    ];
    const { update } = renderTaskCard(branches, undefined);
    const places = () => [
      ...nodes().map((n) => n.parentElement!.getAttribute("transform")),
      ...Array.from(document.querySelectorAll('nav svg path[class*="edge"]')).map((e) => e.getAttribute("d")),
    ];
    const height = () => Number(document.querySelector("nav svg[viewBox^='0 0 '][class*=graph]")!.getAttribute("height"));
    const before = places();
    const low = height();
    update({ agentTasks: [started("a", { stageId: "4" }), started("b", { stageId: "5" })] });
    expect(places()).toEqual(before);
    expect(height()).toBeGreaterThan(low);
    // The task run of the lowest branch is next to its node. The other one names its stage.
    expect(texts()).toEqual([["b", "Running"], ["a", "Running · Unit"]]);
  });

  it("the panel of a row stays directly below the row, and the task run hangs after it", () => {
    stubFrameWidth(400);
    renderTaskCard(STAGES, [started("notes")]);
    fireEvent.click(stageLink("Review"));
    const panel = screen.getByRole("region", { name: "Agent tasks in Review" });
    expect(stageLink("Review").nextElementSibling).toBe(panel);
    expect(panel.nextElementSibling).toContainElement(hangs()[0] as HTMLElement);
  });

  it("the header row of a run with one stage holds its task run", () => {
    stubFrameWidth(400);
    renderTaskCard([taskStage("2", "Review")], [started("notes", { state: "failed", errorCode: "exit_nonzero" })]);
    expect(texts()).toEqual([["notes", "Failed: The command failed."]]);
    const header = screen.getByRole("button", { name: /^Review: .*notes Failed/ });
    expect(header.querySelector(".lucide-bot")).not.toBeNull();
    expect(header).not.toHaveTextContent("Failed");
  });
});
