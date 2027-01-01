import { afterEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { stubFrameWidth } from "../../test/frameWidth";
import { createRunTask, createShortRunTask } from "../../test/agentTaskFactories";
import { renderTaskCard } from "../../test/taskCard";
import type { RunAgentTask, RunStage } from "../../types";
import { PipelineCard } from "./PipelineCard";
import { StageFrame } from "./StageFrame";

const NO_FRAMES: never[] = [];
const T0 = Date.parse("2026-01-01T00:00:00Z");
const stage = (stageId: string, name: string, over: Partial<RunStage> = {}): RunStage => ({
  stageId,
  name,
  status: "SUCCESS",
  startedAt: new Date(T0 + Number(stageId) * 1000).toISOString(),
  durationMs: 1000,
  ...over,
});
const THREE = [stage("1", "Build"), stage("2", "Test"), stage("3", "Ship")];

function renderCard(stages: RunStage[], current: string | null = null) {
  const onSelect = vi.fn();
  let props = { stages, current };
  const tree = () => (
    <StageFrame frames={NO_FRAMES} version={0} terminal {...props}>
      <PipelineCard onSelect={onSelect} skipTo="after" />
    </StageFrame>
  );
  const view = render(tree());
  return {
    onSelect,
    update: (next: Partial<typeof props>) => {
      props = { ...props, ...next };
      view.rerender(tree());
    },
  };
}

const nav = () => within(screen.getByRole("navigation", { name: "Stages" }));
/** The nodes of the SVG. A row of the list is an HTML link. */
const nodes = () => Array.from(document.querySelectorAll<SVGAElement>("nav svg a"));
const marks = () => Array.from(document.querySelectorAll<HTMLElement | SVGElement>("nav [aria-current]")).map((n) => n.dataset.key);
const control = (name: RegExp) => nav().getByRole("button", { name });

afterEach(() => vi.unstubAllGlobals());

describe("two forms", () => {
  it("A narrow frame shows the vertical list", () => {
    const setWidth = stubFrameWidth(639);
    renderCard(THREE);
    expect(screen.getByRole("heading", { name: "Pipeline" })).toBeInTheDocument();
    expect(nav().getAllByRole("listitem")).toHaveLength(3);
    expect(nodes()).toHaveLength(0);
    expect(screen.queryByRole("button", { name: /^Show/ })).toBeNull();

    setWidth(640);
    expect(nodes()).toHaveLength(3);
    expect(nav().queryByRole("list")).toBeNull();
  });

  it("A run with one stage shows one node in a wide frame", () => {
    stubFrameWidth(900);
    renderCard(THREE.slice(0, 1));
    expect(nodes()).toHaveLength(1);
    expect(nav().queryByRole("button")).toBeNull();
  });

  it("A freestyle run shows no graph", () => {
    stubFrameWidth(900);
    renderCard([]);
    expect(screen.getByText("This run has no stages.")).toBeInTheDocument();
    expect(document.querySelector("nav svg")).toBeNull();
    expect(nav().queryByRole("list")).toBeNull();
    expect(screen.queryByRole("button")).toBeNull();
    expect(screen.queryByRole("link")).toBeNull();
  });

  it("listInPlaceOfGraph", () => {
    stubFrameWidth(900);
    renderCard(THREE, "2");
    const button = screen.getByRole("button", { name: "Show list" });
    expect(button.closest("svg")).toBeNull();
    button.focus();
    fireEvent.click(button);
    expect(nodes()).toHaveLength(0);
    expect(nav().getByRole("link", { name: /^Test/ })).toHaveAttribute("aria-current", "true");
    expect(screen.getByRole("button", { name: "Show graph" })).toHaveFocus();

    fireEvent.click(screen.getByRole("button", { name: "Show graph" }));
    expect(marks()).toEqual(["2"]);
    expect(screen.getByRole("button", { name: "Show list" })).toHaveFocus();
  });

  it("noResizeObserver", () => {
    vi.stubGlobal("ResizeObserver", undefined);
    renderCard(THREE);
    expect(nodes()).toHaveLength(3);
  });

  it("calls one handler from both forms", () => {
    stubFrameWidth(900);
    const { onSelect } = renderCard(THREE);
    fireEvent.click(nav().getByRole("link", { name: /^Test/ }));
    fireEvent.click(screen.getByRole("button", { name: "Show list" }));
    fireEvent.click(nav().getByRole("link", { name: /^Ship/ }));
    expect(onSelect.mock.calls).toEqual([["2"], ["3"]]);
  });
});

describe("hidden nodes", () => {
  /** 300 trunk stages. Stage 7 holds the branch 401 with the nested stage 42x, and stage 9 holds one branch. */
  const large = [
    ...Array.from({ length: 300 }, (_, i) => stage(String(i + 1), `S${i + 1}`)),
    stage("401", "Branch: Unit", { parentId: "7", nodeType: "parallel" }),
    stage("402", "Compile", { parentId: "401" }),
    stage("403", "Branch: Web", { parentId: "9", nodeType: "parallel" }),
  ];

  it("opens each control around the marked stage", () => {
    renderCard(large, "402");
    expect(control(/^Branches in S7/)).toHaveAttribute("aria-expanded", "true");
    expect(control(/^Stages in Unit/)).toHaveAttribute("aria-expanded", "true");
    expect(marks()).toEqual(["402"]);
  });

  it("opens one bundle at a time, and moves a lost focus to the control of the closed bundle", () => {
    const { update } = renderCard(large, "402");
    nodes().find((n) => n.dataset.key === "401")!.focus();
    update({ current: "403" });
    expect(marks()).toEqual(["403"]);
    const closed = control(/^Branches in S7/);
    expect(closed).toHaveAttribute("aria-expanded", "false");
    expect(closed).toHaveFocus();
  });

  it("moves a lost focus from the control of a nested list to the control of its closed bundle", () => {
    const { update } = renderCard(large, "402");
    control(/^Stages in Unit/).focus();
    update({ current: "403" });
    expect(control(/^Branches in S7/)).toHaveFocus();
  });

  it("opens a control that a person closed for another stage in it", () => {
    const stages = [stage("1", "Build"), stage("2", "Compile", { parentId: "1" }), stage("3", "Link", { parentId: "1" })];
    const { update } = renderCard(stages, "2");
    fireEvent.click(control(/^Stages in Build/));
    update({ current: "1" });
    update({ current: "2" });
    expect(marks()).toEqual(["list:1"]);
    update({ current: "3" });
    expect(marks()).toEqual(["3"]);
    update({ current: "2" });
    expect(marks()).toEqual(["2"]);
  });

  it("closeKeepsMark", () => {
    const { update } = renderCard(large, "402");
    const list = control(/^Stages in Unit/);
    list.focus();
    fireEvent.click(list);
    expect(marks()).toEqual(["list:401"]);
    expect(list).toHaveAccessibleName("Stages in Unit, 1 stage, Compile");
    expect(list).toHaveFocus();

    const bundle = control(/^Branches in S7/);
    bundle.focus();
    fireEvent.click(bundle);
    // The trunk node takes the mark of its closed bundle and names the stage.
    expect(marks()).toEqual(["7"]);
    expect(nav().getByRole("link", { name: "S7: Passed, 1s. Stage in view: Compile" })).toBeInTheDocument();
    expect(bundle).toHaveAccessibleName("Branches in S7, 1 branch, Compile");
    expect(bundle).toHaveFocus();

    // The next read of the record opens nothing.
    update({ stages: large.map((s) => ({ ...s })) });
    expect(marks()).toEqual(["7"]);
    expect(bundle).toHaveAttribute("aria-expanded", "false");

    // The mark leaves the bundle and comes back to the same stage.
    update({ current: "20" });
    update({ current: "402" });
    expect(marks()).toEqual(["7"]);

    // A user opens it again, and a move of the mark to another hidden stage opens its bundle.
    fireEvent.click(bundle);
    expect(marks()).toEqual(["list:401"]);
    update({ current: "403" });
    expect(marks()).toEqual(["403"]);
  });

  it("opens the list of a stage whose parent arrives in a later record", () => {
    const { update } = renderCard([stage("1", "Build"), stage("2", "Compile", { parentId: undefined })], "2");
    expect(marks()).toEqual(["2"]);
    update({ stages: [stage("1", "Build"), stage("2", "Compile", { parentId: "1" })] });
    expect(control(/^Stages in Build/)).toHaveAttribute("aria-expanded", "true");
    expect(marks()).toEqual(["2"]);
  });
});

describe("task nodes", () => {
  const STAGES = [stage("1", "Build"), stage("2", "Review", { status: "IN_PROGRESS" }), stage("3", "Ship")];
  const link = (name: string) => nav().getByRole("link", { name: new RegExp(`^${name}: `) });
  const lines = (name: string) => Array.from(link(name).querySelectorAll("[data-task-line]")).map((l) => l.textContent);
  const taskMark = (name: string) => link(name).querySelector('[data-mark="task"]');
  const run = (stepId: string, over: Partial<RunAgentTask> = {}) => createRunTask({ stepId, task: stepId, ...over });

  it("A task node shows two states", () => {
    stubFrameWidth(900);
    renderTaskCard(STAGES, [run("review", { state: "waiting_approval" })]);
    expect(lines("Review")).toEqual(["Waiting for approval"]);
    expect(taskMark("Review")).not.toBeNull();
    expect(link("Review")).toHaveTextContent("Running");
    expect(link("Review").querySelector(".lucide-loader-circle")).not.toBeNull();
    expect(link("Review")).toHaveAccessibleName(/^Review: Running, .*\. 1 agent task: review Waiting for approval$/);
    expect(taskMark("Build")).toBeNull();
    expect(link("Build")).not.toHaveAttribute("aria-expanded");
  });

  it("A failed task run with no propagation", () => {
    stubFrameWidth(900);
    renderTaskCard([stage("2", "Review"), stage("3", "Ship")], [run("a", { state: "failed", errorCode: "exit_nonzero" })]);
    expect(link("Review").querySelector(".lucide-check")).not.toBeNull();
    expect(lines("Review")).toEqual(["Failed"]);
    expect(link("Review")).toHaveAccessibleName("Review: Passed, 1s. 1 agent task: a Failed: The command failed");
  });

  it("Five task runs in one stage", () => {
    stubFrameWidth(900);
    renderTaskCard(STAGES, ["a", "b", "c", "d", "e"].map((id) => run(id)));
    expect(lines("Review")).toHaveLength(3);
    expect(link("Review")).toHaveTextContent("+2 more");
  });

  it("A waiting task run has a line", () => {
    stubFrameWidth(900);
    renderTaskCard(STAGES, [
      run("a", { state: "completed" }), run("b", { state: "failed" }), run("c"), run("d"), run("e", { state: "waiting_approval" }),
    ]);
    expect(lines("Review")).toEqual(["Waiting for approval", "Completed", "Failed"]);
  });

  it("A declarative parallel stage holds the task run", () => {
    stubFrameWidth(900);
    renderTaskCard(
      [
        stage("1", "Checks"),
        stage("11", "Branch: Unit", { parentId: "1", nodeType: "parallel" }),
        stage("13", "Unit", { parentId: "11" }),
        stage("12", "Branch: Lint", { parentId: "1", nodeType: "parallel" }),
      ],
      [run("a", { stageId: "13" })],
    );
    expect(nav().getAllByRole("link", { name: /Unit/ })).toHaveLength(1);
    expect(lines("Unit")).toEqual(["Running"]);
  });

  it("A short entry makes a task node", () => {
    stubFrameWidth(900);
    renderTaskCard(STAGES, [createShortRunTask({ state: "waiting_approval" })]);
    expect(taskMark("Review")).not.toBeNull();
    expect(lines("Review")).toEqual(["Waiting for approval"]);
  });

  it.each([900, 400])("An unknown state shows its text in a frame of %i pixels", (width) => {
    stubFrameWidth(width);
    renderTaskCard(STAGES, [run("a", { state: "on hold for now" as never }), run("b", { state: "constructor" as never })]);
    expect(link("Review")).toHaveTextContent(/on hold for now\s*constructor/);
    expect(link("Review")).toHaveAccessibleName(/2 agent tasks: a on hold for now, b constructor$/);
  });

  it("shows the reason of the stage beside the task lines", () => {
    stubFrameWidth(900);
    renderTaskCard([stage("2", "Review", { status: "FAILURE", error: "The task failed" }), stage("3", "Ship")], [run("a", { state: "failed" })]);
    expect(link("Review")).toHaveTextContent("Failed · 1s · The task failed");
  });

  it("A narrow frame shows the task state in the list", () => {
    stubFrameWidth(400);
    renderTaskCard(STAGES, [run("a", { state: "waiting_approval" }), run("b"), run("c"), run("d")]);
    expect(link("Review").querySelector(".lucide-bot")).not.toBeNull();
    expect(link("Review")).toHaveTextContent(/Waiting for approval.*Running.*Running.*\+1 more/);
    expect(link("Review")).toHaveAccessibleName(/4 agent tasks: a Waiting for approval, b Running, c Running, d Running$/);
    expect(link("Build").querySelector(".lucide-bot")).toBeNull();
  });

  /** The entries of one step, whose last attempt has the given state. Each earlier attempt is skipped. */
  const attempts = (count: number, last: Partial<RunAgentTask>) =>
    Array.from({ length: count }, (_, i) =>
      run("review", { attempt: i + 1, runId: `r${i + 1}`, ...(i + 1 < count ? { state: "skipped", skipReason: "concurrency" } : last) }));
  const details = () => within(screen.getByRole("region", { name: "Agent tasks in Review" }));

  it.each([900, 400])("The fourth attempt of a step runs (%i pixels)", (width) => {
    stubFrameWidth(width);
    renderTaskCard(STAGES, attempts(4, { state: "running" }));
    expect(link("Review")).toHaveTextContent(/Running/);
    expect(link("Review")).not.toHaveTextContent(/Skipped|more/);
    expect(link("Review")).toHaveAccessibleName(/\. 1 agent task: review Running$/);
    fireEvent.click(link("Review"));
    expect(details().getAllByRole("article")).toHaveLength(1);
    expect(details().getByText("Attempt").nextElementSibling).toHaveTextContent(/^4, after 3 earlier attempts$/);
  });

  it("The attempts of a step end", () => {
    stubFrameWidth(900);
    renderTaskCard(STAGES, attempts(10, { state: "skipped", skipReason: "concurrency" }));
    expect(lines("Review")).toEqual(["Skipped"]);
    fireEvent.click(link("Review"));
    expect(details().getAllByRole("article")).toHaveLength(1);
    expect(details().getByText("Attempt").nextElementSibling).toHaveTextContent(/^10, after 9 earlier attempts$/);
  });

  it.each([["failed", "Failed"], ["cancelled", "Cancelled"]] as const)("an earlier attempt that is %s still shows", (state, label) => {
    stubFrameWidth(900);
    renderTaskCard(STAGES, [run("review", { state, runId: "r1" }), run("review", { attempt: 2, runId: "r2" })]);
    expect(lines("Review")).toEqual([label, "Running"]);
    fireEvent.click(link("Review"));
    expect(details().getAllByRole("article")).toHaveLength(2);
    expect(details().getByText("Attempt").nextElementSibling).toHaveTextContent(/^2, after 1 earlier attempt$/);
  });

  it("a first attempt shows no attempt number", () => {
    stubFrameWidth(900);
    renderTaskCard(STAGES, attempts(1, { state: "running" }));
    fireEvent.click(link("Review"));
    expect(details().queryByText("Attempt")).toBeNull();
  });

  it("a new attempt moves the focus from the earlier attempt to the node", () => {
    stubFrameWidth(900);
    const { update } = renderTaskCard(STAGES, attempts(1, { state: "skipped", skipReason: "concurrency" }));
    fireEvent.click(link("Review"));
    details().getByRole("link", { name: "Open the task run" }).focus();
    update({ agentTasks: attempts(2, { state: "pending", runId: undefined }) });
    expect(details().getAllByRole("article")).toHaveLength(1);
    expect(link("Review")).toHaveFocus();
  });

  it("positionsDoNotMove", () => {
    stubFrameWidth(900);
    const nested = [
      ...STAGES,
      stage("4", "Unit", { parentId: "2", nodeType: "parallel" }),
      stage("5", "Lint", { parentId: "2", nodeType: "parallel" }),
    ];
    const { update } = renderTaskCard(nested, undefined);
    const drawing = () => ({
      size: document.querySelector("nav svg")!.getAttribute("viewBox"),
      nodes: nodes().map((n) => [n.dataset.key, n.parentElement!.getAttribute("transform")]),
      boxes: nodes().map((n) => n.querySelector("rect[class*=box]")!.getAttribute("height")),
      edges: Array.from(document.querySelectorAll("nav svg path[class*=edge]")).map((e) => e.getAttribute("d")),
    });
    const before = drawing();
    update({ agentTasks: ["1", "2", "3", "4", "5"].flatMap((stageId) => ["a", "b", "c", "d"].map((id) => run(`${id}${stageId}`, { stageId }))) });
    expect(document.querySelectorAll("[data-task-line]")).toHaveLength(15);
    expect(drawing()).toEqual(before);
    // Each line stays in the box of its node.
    for (const line of document.querySelectorAll("[data-task-line]")) expect(Number(line.getAttribute("y"))).toBeLessThan(64);
  });
});

/** 300 trunk stages. Stage 7 holds the branches 401 and 402, and stage 9 holds the branch 403. */
const LARGE = [
  ...Array.from({ length: 300 }, (_, i) => stage(String(i + 1), `S${i + 1}`)),
  stage("401", "Unit", { parentId: "7", nodeType: "parallel" }),
  stage("402", "Lint", { parentId: "7", nodeType: "parallel" }),
  stage("403", "Scan", { parentId: "9", nodeType: "parallel" }),
];
/** A trunk stage with a nested list, whose heading starts closed. */
const SMALL = [...THREE, stage("21", "Inner", { parentId: "2" })];
const at = (stageId: string, over: Partial<RunAgentTask> = {}) => createRunTask({ stepId: `s${stageId}${over.state ?? ""}`, stageId, ...over });

describe("hidden task runs", () => {
  const trunk = (id: string) => nodes().find((n) => n.dataset.key === id)!;
  const badge = (id: string) => trunk(id).querySelector('[data-mark="hidden-tasks"]');

  it("A closed bundle hides a task run that waits", () => {
    stubFrameWidth(900);
    renderTaskCard(LARGE, [at("401"), at("401", { state: "completed" }), at("402", { state: "waiting_approval" })]);
    expect(badge("7")).toHaveTextContent("3");
    expect(badge("7")!.querySelector('[data-mark="approval"]')).not.toBeNull();
    expect(trunk("7")).toHaveAccessibleName("S7: Passed, 1s. 3 agent tasks inside, waiting for approval");
    expect(trunk("7").querySelector(".lucide-check")).not.toBeNull();
    expect(badge("9")).toBeNull();

    // An open bundle shows its own nodes, so its trunk node has no count.
    fireEvent.click(control(/^Branches in S7/));
    expect(badge("7")).toBeNull();
    expect(document.querySelectorAll("[data-task-line]")).toHaveLength(3);
  });

  it("A hidden entry is not counted", () => {
    stubFrameWidth(900);
    renderTaskCard(LARGE, [at("401")]);
    expect(badge("7")).toHaveTextContent("1");
  });

  it("A hidden entry gives no approval mark on a bundle", () => {
    stubFrameWidth(900);
    renderTaskCard(LARGE, [at("401")]);
    expect(badge("7")!.querySelector('[data-mark="approval"]')).toBeNull();
    expect(trunk("7")).toHaveAccessibleName("S7: Passed, 1s. 1 agent task inside");
  });

  it("A closed heading hides a task run that waits", () => {
    stubFrameWidth(900);
    renderTaskCard(SMALL, [at("21", { state: "waiting_approval" })], { current: "1" });
    const heading = control(/^Stages in Test/);
    expect(heading).toHaveAccessibleName("Stages in Test, 1 stage, 1 agent task inside, waiting for approval");
    expect(heading.querySelector(".lucide-hand")).not.toBeNull();
    fireEvent.click(heading);
    expect(control(/^Stages in Test/)).toHaveAccessibleName("Stages in Test, 1 stage");
  });

  it("A hidden entry gives no approval mark on a heading", () => {
    stubFrameWidth(900);
    renderTaskCard(SMALL, [at("3")], { current: "1" });
    const heading = control(/^Stages in Test/);
    expect(heading).toHaveAccessibleName("Stages in Test, 1 stage");
    expect(heading.querySelector(".lucide-bot, .lucide-hand")).toBeNull();
  });

  it("a closed group of the list names the task runs that it hides", () => {
    stubFrameWidth(400);
    renderTaskCard(Array.from({ length: 14 }, (_, i) => stage(String(i + 1), `S${i + 1}`)), [at("5", { state: "waiting_approval" })]);
    const group = nav().getByRole("button", { name: /^14 stages passed/ });
    expect(group).toHaveAccessibleName(/1 agent task inside, waiting for approval$/);
  });
});

describe("close around a panel", () => {
  const panel = () => screen.queryByRole("region", { name: /^Agent tasks in/ });

  it.each([900, 400])("a selected stage that goes away closes its panel for good (%i pixels)", (width) => {
    stubFrameWidth(width);
    const tasks = [at("2")];
    const { update } = renderTaskCard(THREE, tasks, { current: "3" });
    fireEvent.click(nav().getByRole("link", { name: /^Test: / }));
    within(panel()!).getByRole("link", { name: "Open the task run" }).focus();
    update({ stages: [THREE[0], THREE[2]] });
    expect(panel()).toBeNull();
    expect(nav().getByRole("link", { name: /^Ship: / })).toHaveFocus();
    update({ stages: THREE });
    expect(nav().getByRole("link", { name: /^Test: / })).toBeInTheDocument();
    expect(panel()).toBeNull();
  });

  it("the end of the last entry of a stage moves the focus from the panel to the node", () => {
    stubFrameWidth(900);
    const { update } = renderTaskCard(THREE, [at("2")], { current: "3" });
    fireEvent.click(nav().getByRole("link", { name: /^Test: / }));
    within(panel()!).getByRole("link", { name: "Open the task run" }).focus();
    update({ agentTasks: undefined });
    expect(panel()).toBeNull();
    expect(nav().getByRole("link", { name: /^Test: / })).toHaveFocus();
  });

  it("the focus goes to the element after the card when no stage stays", () => {
    stubFrameWidth(900);
    const { update } = renderTaskCard(THREE, [at("2")]);
    nav().getByRole("link", { name: /^Test: / }).focus();
    update({ stages: [] });
    expect(screen.getByText("after the card")).toHaveFocus();
  });

  it("a record takes no focus from a person who left the card", () => {
    stubFrameWidth(900);
    const { update } = renderTaskCard(THREE, [at("2")]);
    const link = nav().getByRole("link", { name: /^Test: / });
    link.focus();
    link.blur();
    update({ stages: THREE.map((s) => ({ ...s, durationMs: 2000 })) });
    expect(document.body).toHaveFocus();
  });

  it("A user closes the bundle of the selected node", () => {
    stubFrameWidth(900);
    renderTaskCard(LARGE, [at("401")], { current: "401" });
    fireEvent.click(nav().getByRole("link", { name: /^Unit/ }));
    within(panel()!).getByRole("link", { name: "Open the task run" }).focus();
    fireEvent.click(control(/^Branches in S7/));
    expect(panel()).toBeNull();
    expect(control(/^Branches in S7/)).toHaveFocus();
    expect(marks()).toEqual(["7"]);
  });

  it("A user closes the nested heading of the selected node", () => {
    stubFrameWidth(900);
    const tasks = [at("21")];
    const { update } = renderTaskCard(SMALL, tasks, { current: "21" });
    fireEvent.click(nav().getByRole("link", { name: /^Inner/ }));
    nav().getByRole("link", { name: /^Inner/ }).focus();
    fireEvent.click(control(/^Stages in Test/));
    expect(panel()).toBeNull();
    expect(control(/^Stages in Test/)).toHaveFocus();
    expect(control(/^Stages in Test/)).toHaveAccessibleName(/Inner/);
    expect(marks()).toEqual(["list:2"]);
    update({ stages: SMALL.map((s) => ({ ...s })), agentTasks: [...tasks] });
    expect(control(/^Stages in Test/)).toHaveAttribute("aria-expanded", "false");
    expect(panel()).toBeNull();
  });

  it("the close of a group of the list closes the panel in it", () => {
    stubFrameWidth(400);
    const { card } = renderTaskCard(Array.from({ length: 14 }, (_, i) => stage(String(i + 1), `S${i + 1}`)), [at("5")]);
    act(() => card.current!.showTask(at("5")));
    expect(panel()!.closest("li")).toBe(nav().getByRole("link", { name: /^S5:/ }).closest("li"));
    fireEvent.click(nav().getByRole("button", { name: /^14 stages passed/ }));
    expect(panel()).toBeNull();
    expect(nav().queryByRole("link", { name: /^S5:/ })).toBeNull();
  });

  it("a move of the mark to another bundle closes the panel of a large run", () => {
    stubFrameWidth(900);
    const { update } = renderTaskCard(LARGE, [at("401")], { current: "401" });
    fireEvent.click(nav().getByRole("link", { name: /^Unit/ }));
    nav().getByRole("link", { name: /^Unit/ }).focus();
    update({ current: "403" });
    expect(panel()).toBeNull();
    expect(control(/^Branches in S7/)).toHaveFocus();
  });
});
