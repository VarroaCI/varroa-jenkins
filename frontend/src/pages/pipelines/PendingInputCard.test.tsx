import { act, fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import type { RunInput } from "../../types";
import { PendingInputCard } from "./PendingInputCard";

const input = (name: string): RunInput => ({
  id: "Approve",
  message: "Approve?",
  parameters: [{ name, type: "StringParameterDefinition" }],
});

describe("PendingInputCard", () => {
  it("sends no edit of an earlier step that had the same id", () => {
    const onProceed = vi.fn();
    const card = (name: string) => (
      <PendingInputCard inputs={[input(name)]} canWrite onProceed={onProceed} onAbort={vi.fn()} />
    );
    const { rerender } = render(card("VERSION"));
    fireEvent.change(screen.getByLabelText("VERSION"), { target: { value: "1.4" } });

    rerender(card("REGION"));
    fireEvent.change(screen.getByLabelText("REGION"), { target: { value: "eu" } });
    fireEvent.click(screen.getByRole("button", { name: "Proceed" }));

    expect(onProceed).toHaveBeenCalledWith("Approve", { REGION: "eu" });
  });

  it("sends no edit that an answered step with the same id and name left", async () => {
    const onProceed = vi.fn();
    const card = () => (
      <PendingInputCard inputs={[input("VERSION")]} canWrite onProceed={onProceed} onAbort={vi.fn()} />
    );
    const { rerender } = render(card());
    fireEvent.change(screen.getByLabelText("VERSION"), { target: { value: "1.4" } });
    fireEvent.click(screen.getByRole("button", { name: "Proceed" }));
    expect(onProceed).toHaveBeenLastCalledWith("Approve", { VERSION: "1.4" });
    await flushRequests();

    rerender(card());
    fireEvent.click(screen.getByRole("button", { name: "Proceed" }));

    expect(onProceed).toHaveBeenLastCalledWith("Approve", {});
  });

  it("keeps the typed value when Proceed is refused, and sends it again", async () => {
    const onProceed = vi
      .fn()
      .mockRejectedValueOnce(new Error("refused"))
      .mockResolvedValue(undefined);
    render(<PendingInputCard inputs={[input("VERSION")]} canWrite onProceed={onProceed} onAbort={vi.fn()} />);
    fireEvent.change(screen.getByLabelText("VERSION"), { target: { value: "1.4" } });
    fireEvent.click(screen.getByRole("button", { name: "Proceed" }));
    await flushRequests();

    expect(screen.getByLabelText<HTMLInputElement>("VERSION").value).toBe("1.4");
    fireEvent.click(screen.getByRole("button", { name: "Proceed" }));

    expect(onProceed).toHaveBeenLastCalledWith("Approve", { VERSION: "1.4" });
  });

  it("keeps the edits when Abort is refused", async () => {
    const onProceed = vi.fn().mockResolvedValue(undefined);
    const onAbort = vi.fn().mockRejectedValueOnce(new Error("refused")).mockResolvedValue(undefined);
    render(<PendingInputCard inputs={[input("VERSION")]} canWrite onProceed={onProceed} onAbort={onAbort} />);
    fireEvent.change(screen.getByLabelText("VERSION"), { target: { value: "1.4" } });
    fireEvent.click(screen.getByRole("button", { name: "Abort" }));
    await flushRequests();

    expect(screen.getByLabelText<HTMLInputElement>("VERSION").value).toBe("1.4");
    fireEvent.click(screen.getByRole("button", { name: "Proceed" }));

    expect(onProceed).toHaveBeenLastCalledWith("Approve", { VERSION: "1.4" });
  });
});

/** Lets the refused requests of a test settle before the test reads the card. */
function flushRequests() {
  return act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
}
