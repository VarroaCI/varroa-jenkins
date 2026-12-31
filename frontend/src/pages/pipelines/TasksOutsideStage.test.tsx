import { act, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createRunTask, createShortRunTask } from "../../test/agentTaskFactories";
import { stubFrameWidth } from "../../test/frameWidth";
import { renderTaskCard, taskStage } from "../../test/taskCard";

const STAGES = [taskStage("1", "Build"), taskStage("2", "Review")];
const block = () => screen.queryByRole("region", { name: "Tasks outside a stage" });

beforeEach(() => void stubFrameWidth(900));
afterEach(() => vi.unstubAllGlobals());

describe("outside a stage", () => {
  it("A step outside each stage", () => {
    renderTaskCard(STAGES, [createRunTask({ stageId: "", exitCode: 0, state: "completed" })]);
    expect(within(block()!).getByRole("heading", { name: /dependency-update/ })).toBeInTheDocument();
    expect(within(block()!).getByText("Exit code")).toBeInTheDocument();
    expect(document.querySelector('[data-mark="task"]')).toBeNull();
    const nav = screen.getByRole("navigation", { name: "Stages" });
    expect(nav.compareDocumentPosition(block()!)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
  });

  it("A scripted build with no stage", () => {
    renderTaskCard([], [createRunTask({ stageId: "" })]);
    expect(screen.getByText("This run has no stages.").compareDocumentPosition(block()!)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    expect(document.querySelector("nav svg")).toBeNull();
  });

  it("shows below the list form", () => {
    stubFrameWidth(400);
    renderTaskCard(STAGES, [createRunTask({ stageId: "19" })]);
    expect(within(screen.getByRole("navigation", { name: "Stages" })).getAllByRole("listitem")).toHaveLength(2);
    expect(block()).toBeInTheDocument();
  });

  it("an entry moves to its node when the record holds its stage", () => {
    const { update } = renderTaskCard(STAGES, [createRunTask({ stageId: "19" })]);
    expect(block()).toBeInTheDocument();
    update({ stages: [...STAGES, taskStage("19", "Late")] });
    expect(block()).toBeNull();
    expect(screen.getByRole("link", { name: /^Late: .*agent task/ })).toBeInTheDocument();
  });

  it("a short entry shows the task and the state alone", () => {
    renderTaskCard(STAGES, [createShortRunTask({ stageId: "" })]);
    expect(within(block()!).getByRole("article").textContent).toBe("dependency-updateRunning");
  });

  it("showTask moves the focus to the entry, and it selects no stage", () => {
    const entry = createRunTask({ stepId: "b", stageId: "", task: "docs" });
    const { card, onSelect } = renderTaskCard(STAGES, [createRunTask({ stageId: "" }), entry]);
    act(() => card.current!.showTask(entry));
    expect(document.activeElement?.textContent).toContain("docs");
    expect(onSelect).not.toHaveBeenCalled();
  });
});
