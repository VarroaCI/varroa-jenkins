import { afterEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { stubFrameWidth } from "../../test/frameWidth";
import type { RunStage } from "../../types";
import { PipelineCard } from "./PipelineCard";
import { StageBar, StageFrame } from "./StageFrame";

const T0 = Date.parse("2026-01-01T00:00:00Z");

const NO_FRAMES: never[] = [];

/** Stages that each take ten seconds, one after the other. */
function sequence(...defs: [name: string, status: string, over?: Partial<RunStage>][]): RunStage[] {
  return defs.map(([name, status, over], i) => ({
    stageId: String(i + 1),
    name,
    status,
    startedAt: new Date(T0 + i * 10_000).toISOString(),
    durationMs: 10_000,
    ...over,
  }));
}

/** Renders the card and the log in a frame of 400 pixels, which shows the list form and the stage bar. */
function renderFrame(stages: RunStage[], current: string | null = null, reveal: string | null = null) {
  stubFrameWidth(400);
  const onSelect = vi.fn();
  const frame = (c: string | null) => (
    <StageFrame stages={stages} frames={NO_FRAMES} version={0} terminal current={c} reveal={reveal}>
      <PipelineCard onSelect={onSelect} skipTo="after" />
      <StageBar onSelect={onSelect}>
        <p>log</p>
      </StageBar>
    </StageFrame>
  );
  const view = render(frame(current));
  return { onSelect, setCurrent: (c: string | null) => view.rerender(frame(c)) };
}
afterEach(() => vi.unstubAllGlobals());

const bar = () => within(screen.getByRole("group", { name: "Stage in view" }));
const nav = () => within(screen.getByRole("navigation", { name: "Stages" }));
const marked = () =>
  Array.from(document.querySelectorAll("nav [aria-current]")).map((n) => n.getAttribute("aria-label"));

const FAILED = sequence(
  ["Checkout", "SUCCESS"],
  ["Reports", "UNSTABLE"],
  ["Test", "FAILURE", { error: "script returned exit code 1\n\tat x" }],
  ["Deploy", "NOT_EXECUTED"],
);

describe("StageFrame", () => {
  it("names each row by its stage, its status word, its duration, and its reason", () => {
    renderFrame(FAILED);
    expect(nav().getAllByRole("link").map((a) => a.getAttribute("aria-label"))).toEqual([
      "Checkout: Passed, 10s",
      "Reports: Unstable, 10s",
      "Test: Failed, 10s. script returned exit code 1",
      "Deploy: Not executed",
    ]);
    // A stage that did not pass shows its status word, and no invented reason.
    expect(nav().getByText("Unstable")).toBeInTheDocument();
    expect(nav().getByText("Failed: script returned exit code 1")).toBeInTheDocument();
    expect(screen.getByText("log")).toBeInTheDocument();
  });

  it("shows a dash for a stage that ran and holds no time, and no bar for it", () => {
    renderFrame(sequence(["Build", "SUCCESS"], ["Test", "ABORTED", { durationMs: undefined }]));
    const row = nav().getByRole("link", { name: "Test: Aborted, —" });
    expect(row.querySelector('[style*="width"]')).toBeNull();
  });

  it("puts every bar on one time axis", () => {
    renderFrame(sequence(["Build", "SUCCESS"], ["Test", "SUCCESS"], ["Unit", "SUCCESS", { parentId: "2" }], ["Ship", "SUCCESS"]));
    const fill = (name: string) =>
      nav().getByRole("link", { name: new RegExp(`^${name}`) }).querySelector<HTMLElement>('[style*="width"]')!;
    expect(fill("Test").style.left).toBe("25%");
    expect(fill("Unit").style.left).toBe("50%");
    expect(fill("Ship").style.width).toBe("25%");
    // The track of a nested row starts where the track of its parent starts.
    expect(fill("Unit").parentElement!.style.marginLeft).toBe("-16px");
  });

  it("marks one row, and moves the mark with the stage of the log", () => {
    const { setCurrent } = renderFrame(FAILED, "3");
    expect(marked()).toEqual(["Test: Failed, 10s. script returned exit code 1"]);
    setCurrent("1");
    expect(marked()).toEqual(["Checkout: Passed, 10s"]);
  });

  it("marks the branch for a line of the stage that the branch holds", () => {
    renderFrame(
      [
        { stageId: "1", name: "Tests", status: "SUCCESS" },
        { stageId: "2", name: "Branch: Go", status: "SUCCESS", parentId: "1", nodeType: "parallel" },
        { stageId: "3", name: "Go", status: "SUCCESS", parentId: "2" },
      ],
      "3",
    );
    expect(marked()).toEqual(["Go: Passed, —"]);
  });

  it("selects a stage from its row", () => {
    const { onSelect } = renderFrame(FAILED);
    fireEvent.click(nav().getByRole("link", { name: /^Test/ }));
    expect(onSelect.mock.calls).toEqual([["3"]]);
  });

  it("folds a long run, marks the closed group that holds the stage, and keeps the control when it opens", () => {
    renderFrame(sequence(...Array.from({ length: 13 }, (_, i): [string, string] => [`Step ${i + 1}`, "SUCCESS"])), "4");
    const group = nav().getByRole("button", { name: "13 stages passed, 2m 10s, Step 4" });
    expect(group).toHaveAttribute("aria-expanded", "false");
    expect(nav().queryAllByRole("link")).toHaveLength(0);
    expect(marked()).toEqual(["13 stages passed, 2m 10s, Step 4"]);

    fireEvent.click(group);
    expect(group).toBeInTheDocument();
    expect(group).toHaveAttribute("aria-expanded", "true");
    expect(nav().getAllByRole("link")).toHaveLength(13);
    expect(marked()).toEqual(["Step 4: Passed, 10s"]);

    fireEvent.click(group);
    expect(nav().queryAllByRole("link")).toHaveLength(0);
  });

  it("shows one header row and no list for a run with one stage", () => {
    const { onSelect } = renderFrame(sequence(["Build", "SUCCESS"]));
    expect(nav().queryByRole("list")).toBeNull();
    expect(nav().getAllByRole("button")).toHaveLength(1);
    const header = nav().getByRole("button", { name: "Build: Passed, 10s" });
    expect(header).not.toHaveAttribute("aria-expanded");
    expect(header).toHaveAttribute("aria-current", "true");
    fireEvent.click(header);
    expect(onSelect).toHaveBeenCalledWith("1");
    // The one row is in the card, so no bar repeats it.
    expect(screen.queryByRole("group", { name: "Stage in view" })).toBeNull();
  });

  it("states that a run has no stages, and still shows the log", () => {
    renderFrame([]);
    expect(screen.getByText("This run has no stages.")).toBeInTheDocument();
    expect(nav().queryByRole("button")).toBeNull();
    expect(screen.getByText("log")).toBeInTheDocument();
  });

  it("opens the closed group of the stage that the address names, one time", () => {
    const stages = sequence(...Array.from({ length: 13 }, (_, i): [string, string] => [`Step ${i + 1}`, "SUCCESS"]));
    const { setCurrent } = renderFrame(stages, "4", "4");
    const group = nav().getByRole("button", { name: /^13 stages passed/ });
    expect(group).toHaveAttribute("aria-expanded", "true");
    fireEvent.click(group);
    setCurrent("5");
    expect(group).toHaveAttribute("aria-expanded", "false");
  });

  it("opens the list from the stage bar, and a selection closes it and returns the focus", () => {
    const { onSelect } = renderFrame(FAILED, "2");
    const main = bar().getByRole("button", { name: "Reports: Unstable, 10s. 4 stages" });
    expect(main).toHaveAttribute("aria-expanded", "false");
    expect(bar().queryByRole("list")).toBeNull();
    fireEvent.click(main);
    expect(main).toHaveAttribute("aria-expanded", "true");
    fireEvent.click(bar().getByRole("link", { name: /^Test/ }));
    expect(main).toHaveAttribute("aria-expanded", "false");
    expect(main).toHaveFocus();
    expect(onSelect).toHaveBeenCalledWith("3");
    // The list of the card stays open.
    expect(nav().getAllByRole("link")).toHaveLength(4);

    fireEvent.click(main);
    fireEvent.keyDown(main, { key: "Escape" });
    expect(main).toHaveAttribute("aria-expanded", "false");
  });

  it("steps to the stage before and after the marked one", () => {
    const { onSelect, setCurrent } = renderFrame(FAILED, "1");
    expect(bar().getByRole("button", { name: "Previous stage" })).toBeDisabled();
    fireEvent.click(bar().getByRole("button", { name: "Next stage" }));
    expect(onSelect).toHaveBeenLastCalledWith("2");
    setCurrent("4");
    expect(bar().getByRole("button", { name: "Next stage" })).toBeDisabled();
    fireEvent.click(bar().getByRole("button", { name: "Previous stage" }));
    expect(onSelect).toHaveBeenLastCalledWith("3");
  });
});
