import { fireEvent, render, screen } from "@testing-library/react";
import { useState } from "react";
import { describe, expect, it, vi } from "vitest";
import { createRunTask, createShortRunTask } from "../../test/agentTaskFactories";
import type { RunAgentTask } from "../../types";
import { TaskControlConfirm } from "./TaskControlConfirm";

function show(control: "cancel" | "rerun", entries: RunAgentTask[]) {
  const onConfirm = vi.fn();
  const onClose = vi.fn();
  render(<TaskControlConfirm control={control} entries={entries} onConfirm={onConfirm} onClose={onClose} />);
  return { onConfirm, onClose };
}

describe("TaskControlConfirm", () => {
  it("adds the sentence of the short entries to the counts, and leaves out a zero", () => {
    show("cancel", [createRunTask({ stepId: "a", waited: false }), createRunTask({ stepId: "b", waited: false }), createShortRunTask()]);
    expect(screen.getByRole("alertdialog", { name: "Cancel this build" })).toHaveAccessibleDescription(
      "2 started task runs continue. The cancel is also requested for each other task run that the build waits for.",
    );
  });

  it("starts at the safe control, and keeps the Tab key in the dialog", () => {
    const { onConfirm, onClose } = show("cancel", [createRunTask()]);
    const back = screen.getByRole("button", { name: "Back" });
    const confirm = screen.getByRole("button", { name: "Cancel build" });
    expect(back).toHaveFocus();
    fireEvent.keyDown(back, { key: "Tab", shiftKey: true });
    expect(confirm).toHaveFocus();
    fireEvent.keyDown(confirm, { key: "Tab" });
    expect(back).toHaveFocus();
    fireEvent.click(confirm);
    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onClose).not.toHaveBeenCalled();
  });

  it("goes away for Escape, confirms nothing, and gives the focus back to its opener", () => {
    const onConfirm = vi.fn();
    const Page = () => {
      const [open, setOpen] = useState(false);
      return (
        <>
          <button type="button" onClick={() => setOpen(true)}>Open</button>
          {open && <TaskControlConfirm control="cancel" entries={[createRunTask()]} onConfirm={onConfirm} onClose={() => setOpen(false)} />}
        </>
      );
    };
    render(<Page />);
    const opener = screen.getByRole("button", { name: "Open" });
    opener.focus();
    fireEvent.click(opener);
    fireEvent.keyDown(screen.getByRole("button", { name: "Back" }), { key: "Escape" });
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(opener).toHaveFocus();
    expect(onConfirm).not.toHaveBeenCalled();
  });

  it.each([
    ["cancel", [createRunTask({ state: "completed" })], "The cancel stops the build."],
    ["rerun", [], "A new build starts."],
  ] as const)("names no task run when the present record has none for %s", (control, entries, text) => {
    show(control, [...entries]);
    expect(screen.getByRole("alertdialog")).toHaveAccessibleDescription(text);
  });

  it("says that a re-run starts new task runs", () => {
    show("rerun", [createRunTask({ state: "completed" })]);
    expect(screen.getByRole("alertdialog", { name: "Re-run this build" })).toHaveAccessibleDescription("The new build starts new task runs.");
  });
});
