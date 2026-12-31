import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { MemoryRouter, useLocation } from "react-router-dom";
import { createFollowUpApproval, createRunTask, createShortRunTask, createTaskApproval, TASK_RUN_ID } from "../../test/agentTaskFactories";
import { stubFrameWidth } from "../../test/frameWidth";
import { renderTaskCard, taskStage } from "../../test/taskCard";
import { TaskRunBlock } from "./TaskPanel";

const STAGES = [taskStage("1", "Build"), taskStage("2", "Review"), taskStage("3", "Ship")];
const MARKUP = "<img src=x onerror=alert(1)>";
const nav = () => within(screen.getByRole("navigation", { name: "Stages" }));
const node = (name: string) => nav().getByRole("link", { name: new RegExp(`^${name}: `) });
const panel = () => screen.queryByRole("region", { name: /^Agent tasks in/ });
const facts = (el: HTMLElement) =>
  Object.fromEntries(Array.from(el.querySelectorAll("dt")).map((dt) => [dt.textContent, dt.nextElementSibling?.textContent]));
const inPanel = () => facts(panel()!);

beforeEach(() => void stubFrameWidth(900));
afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("task panel", () => {
  it("An ended task run shows its result", () => {
    renderTaskCard(STAGES, [createRunTask({
      state: "completed", exitCode: 0, endedAt: "2026-12-20T10:01:30Z", result: { verdict: "approve", findings: 2 },
      pullRequestUrl: "https://git.example/acme/api/pulls/58",
      cancelledBy: { tenant: "payments" },
    })]);
    fireEvent.click(node("Review"));
    expect(inPanel()).toEqual({
      "Start mode": "Waited", Duration: "1m 30s", "Exit code": "0", "Pull request": "https://git.example/acme/api/pulls/58",
      "Cancelled by": "A build of payments", verdict: "approve", findings: "2",
    });
    expect(screen.getByRole("link", { name: "Open the task run" })).toHaveAttribute(
      "href", `https://varroa.example/pipelines/tenant-a/tasks/dependency-update?run=${TASK_RUN_ID}`);
  });

  it("counts the elapsed time of a live task run", () => {
    vi.useFakeTimers({ now: Date.parse("2026-12-20T10:00:10Z") });
    renderTaskCard(STAGES, [createRunTask()]);
    fireEvent.click(node("Review"));
    expect(inPanel()).toEqual({ "Start mode": "Waited", Elapsed: "10s" });
  });

  it("opens the task run of this dashboard with no reload, and shows no address of another scheme as a link", () => {
    renderTaskCard(STAGES, [createRunTask({
      url: `${window.location.origin}/pipelines/tenant-a/tasks/review?run=x`, pullRequestUrl: "javascript:alert(1)",
    })]);
    fireEvent.click(node("Review"));
    expect(screen.getByRole("link", { name: "Open the task run" })).toHaveAttribute("href", "/pipelines/tenant-a/tasks/review?run=x");
    expect(within(panel()!).getAllByRole("link")).toHaveLength(1);
  });

  it("moves the router to the task run for a click on its link", () => {
    const Where = () => <p>at {useLocation().pathname + useLocation().search}</p>;
    const entry = createRunTask({ url: `${window.location.origin}/pipelines/tenant-a/tasks/review?run=x` });
    render(<MemoryRouter><TaskRunBlock entry={entry} approvals={[]} /><Where /></MemoryRouter>);
    fireEvent.click(screen.getByRole("link", { name: "Open the task run" }));
    expect(screen.getByText("at /pipelines/tenant-a/tasks/review?run=x")).toBeInTheDocument();
  });

  it("A large map is cut", () => {
    const result = Object.fromEntries(Array.from({ length: 20 }, (_, i) => [`key-${i}`, i === 5 ? "x".repeat(500) : "v"]));
    renderTaskCard(STAGES, [createRunTask({ state: "completed", result })]);
    fireEvent.click(node("Review"));
    const shown = inPanel();
    expect(Object.keys(shown).filter((k) => k.startsWith("key-"))).toHaveLength(12);
    expect(shown["key-5"]).toBe(`${"x".repeat(200)}…`);
    expect(within(panel()!).getByText("8 more keys")).toBeInTheDocument();
  });

  it("A result that is no map", () => {
    renderTaskCard(STAGES, [
      createRunTask({ stepId: "a", task: "a", result: "approve" }),
      createRunTask({ stepId: "b", task: "b", result: Array.from({ length: 15 }, (_, i) => `item ${i}`) }),
      createRunTask({ stepId: "c", task: "c", result: null }),
      createRunTask({ stepId: "d", task: "d" }),
    ]);
    fireEvent.click(node("Review"));
    const [a, b, c, d] = within(panel()!).getAllByRole("article");
    expect(within(a).getByText("approve")).toBeInTheDocument();
    expect(within(b).getAllByRole("listitem").map((li) => li.textContent)).toEqual(Array.from({ length: 12 }, (_, i) => `item ${i}`));
    expect(within(b).getByText("3 more items")).toBeInTheDocument();
    expect(within(c).getByText("null")).toBeInTheDocument();
    expect(within(d).queryByText("Result")).toBeNull();
  });

  it("A result holds markup", () => {
    renderTaskCard(STAGES, [
      createRunTask({ stepId: "a", result: { [MARKUP]: MARKUP } }),
      createRunTask({ stepId: "b", result: MARKUP }),
      createRunTask({ stepId: "c", result: [MARKUP] }),
    ]);
    fireEvent.click(node("Review"));
    expect(within(panel()!).getAllByText(MARKUP)).toHaveLength(4);
    expect(document.querySelector("img")).toBeNull();
  });

  it("A reader with a short entry", () => {
    renderTaskCard(STAGES, [createShortRunTask({ state: "failed" })]);
    fireEvent.click(node("Review"));
    expect(within(panel()!).getByRole("article").textContent).toBe("dependency-updateFailed");
    expect(within(panel()!).queryByRole("link")).toBeNull();
  });

  it("The place of the panel in a wide frame", () => {
    renderTaskCard(STAGES, [createRunTask()]);
    fireEvent.click(node("Review"));
    const svg = document.querySelector("nav svg")!;
    expect(svg.compareDocumentPosition(panel()!)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    expect(panel()!.closest("nav")).toHaveAccessibleName("Stages");
    expect(panel()!.compareDocumentPosition(screen.getByText("after the card"))).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
  });

  it("A selection of a task node keeps the graph in view", () => {
    const into = vi.fn();
    const original = Element.prototype.scrollIntoView;
    Element.prototype.scrollIntoView = into;
    const windowScroll = vi.spyOn(window, "scrollTo").mockImplementation(() => {});
    try {
      const { onSelect } = renderTaskCard(STAGES, [createRunTask()]);
      node("Review").focus();
      fireEvent.click(node("Review"));
      expect(onSelect.mock.calls).toEqual([["2"]]);
      expect(panel()).toBeInTheDocument();
      expect(node("Review")).toHaveFocus();
      expect(node("Review")).toHaveAttribute("aria-expanded", "true");
      expect(into).not.toHaveBeenCalled();
      expect(windowScroll).not.toHaveBeenCalled();
    } finally {
      Element.prototype.scrollIntoView = original;
      windowScroll.mockRestore();
    }
  });

  it("Two task runs of one stage", () => {
    renderTaskCard(STAGES, [createRunTask({ stepId: "a", task: "review" }), createRunTask({ stepId: "b", task: "docs" })]);
    fireEvent.click(node("Review"));
    expect(screen.getAllByRole("region", { name: /^Agent tasks in/ })).toHaveLength(1);
    expect(within(panel()!).getAllByRole("article").map((a) => within(a).getByRole("heading", { level: 3 }).textContent))
      .toEqual(["reviewRunning", "docsRunning"]);
  });

  it("the selection of a node with no task run closes the panel", () => {
    renderTaskCard(STAGES, [createRunTask()]);
    fireEvent.click(node("Review"));
    fireEvent.click(node("Ship"));
    expect(panel()).toBeNull();
  });

  it("The panel in a narrow frame", () => {
    stubFrameWidth(400);
    renderTaskCard(STAGES, [createRunTask()]);
    fireEvent.click(node("Review"));
    expect(node("Ship")).toBeInTheDocument();
    expect(panel()!.closest("li")).toBe(node("Review").closest("li"));
    expect(node("Review").nextElementSibling).toBe(panel());
  });

  it("the panel of a build with one stage shows below its header", () => {
    stubFrameWidth(400);
    renderTaskCard([taskStage("2", "Review")], [createRunTask()]);
    const header = nav().getByRole("button", { name: /^Review: / });
    fireEvent.click(header);
    // The panel scrolls in the box of the list, so a long one does not move the page.
    const box = header.nextElementSibling!;
    expect(box.firstElementChild).toBe(panel());
    expect(box.className).toMatch(/list.*withPanel/);
    const css = readFileSync(resolve(import.meta.dirname, "StageFrame.module.css"), "utf-8");
    expect(css).toMatch(/\.list \{[^}]*overflow-y: auto;/);
    expect(css).toMatch(/\.withPanel \{\s*max-height:/);
  });

  it("A scroll to a task stage opens no panel", () => {
    const { update } = renderTaskCard(STAGES, [createRunTask()], { current: "1" });
    update({ current: "2" });
    expect(node("Review")).toHaveAttribute("aria-current", "true");
    expect(panel()).toBeNull();
  });

  it("The list replaces the graph", () => {
    renderTaskCard(STAGES, [createRunTask()], { current: "2" });
    fireEvent.click(node("Review"));
    const button = screen.getByRole("button", { name: "Show list" });
    button.focus();
    fireEvent.click(button);
    expect(document.querySelector("nav svg a")).toBeNull();
    expect(node("Review")).toHaveAttribute("aria-current", "true");
    expect(node("Review").nextElementSibling).toBe(panel());
    expect(screen.getByRole("button", { name: "Show graph" })).toHaveFocus();
  });
});

describe("the change of an approval", () => {
  const entry = createRunTask({ state: "waiting_approval" });

  it("shows on the block of its own task run", () => {
    const other = createRunTask({ stepId: "b", runId: "other", state: "waiting_approval" });
    renderTaskCard(STAGES, [entry, other], { approvals: [{ entry, approval: createTaskApproval() }] });
    fireEvent.click(node("Review"));
    const [a, b] = within(panel()!).getAllByRole("article");
    expect(facts(a)).toMatchObject({ Repository: "https://git.example/acme/api.git", Title: "Update the dependencies" });
    expect(facts(b)).not.toHaveProperty("Repository");
  });

  it("The panel of a follow-up", () => {
    renderTaskCard(STAGES, [entry], { approvals: [{ entry, approval: createFollowUpApproval() }] });
    fireEvent.click(node("Review"));
    const p = within(panel()!);
    expect(p.getByRole("link", { name: "#41" })).toHaveAttribute("href", "https://git.example/acme/api/pulls/41");
    expect(within(p.getByRole("list", { name: "Commits" })).getAllByRole("listitem")).toHaveLength(2);
    expect(within(p.getByRole("list", { name: "Changed files" })).getAllByRole("listitem").map((li) => li.textContent))
      .toEqual(["package-lock.json was in conflict", "package.json"]);
  });
});
