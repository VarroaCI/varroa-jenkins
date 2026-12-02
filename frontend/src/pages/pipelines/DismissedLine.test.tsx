import { describe, it, expect, vi, beforeEach } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { renderWithProviders } from "../../test/render-utils";
import { DismissedLine } from "./DismissedLine";
import * as client from "../../api/client";

vi.mock("../../api/client", async (orig) => {
  const actual = await orig<typeof import("../../api/client")>();
  return { ...actual, restoreRunFailure: vi.fn(async () => ({ runId: "r1" })) };
});

const dismissal = { actor: "alice", at: "2026-12-01T09:00:00Z" };

beforeEach(() => {
  vi.clearAllMocks();
});

describe("DismissedLine", () => {
  it("names the person who dismissed the failure", () => {
    renderWithProviders(<DismissedLine runId="r1" dismissal={dismissal} canWrite={false} onRestored={vi.fn()} />);
    expect(screen.getByText(/alice dismissed this failure from Needs attention/)).toBeInTheDocument();
  });

  it("hides Undo without write", () => {
    renderWithProviders(<DismissedLine runId="r1" dismissal={dismissal} canWrite={false} onRestored={vi.fn()} />);
    expect(screen.queryByRole("button", { name: "Undo" })).toBeNull();
  });

  it("Undo sends the restore and reads the run again", async () => {
    const onRestored = vi.fn();
    renderWithProviders(<DismissedLine runId="r1" dismissal={dismissal} canWrite onRestored={onRestored} />);
    await userEvent.click(screen.getByRole("button", { name: "Undo" }));
    await waitFor(() => expect(client.restoreRunFailure).toHaveBeenCalledWith("r1"));
    await waitFor(() => expect(onRestored).toHaveBeenCalled());
  });
});
