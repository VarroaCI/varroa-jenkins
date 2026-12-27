import { afterEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { stubFrameWidth } from "../../test/frameWidth";
import type { RunStage } from "../../types";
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
