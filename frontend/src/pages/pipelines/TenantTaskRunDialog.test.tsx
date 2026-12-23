import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { fireEvent, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import { renderWithProviders } from "../../test/render-utils";
import { createAgentTask } from "../../test/agentTaskFactories";
import { MAX_INPUT_BYTES } from "./agentTaskInputs";
import { TenantTaskRunDialog } from "./TenantTaskRunDialog";

const RUN = "/api/v1/pipelines/tenant-a/tasks/dependency-update/run";
const server = setupServer();
beforeAll(() => server.listen());
afterEach(() => server.resetHandlers());
afterAll(() => server.close());

/** renderDialog answers the bodies that the dialog sent, and its two callbacks. */
function renderDialog() {
  const bodies: unknown[] = [];
  server.use(http.post(RUN, async ({ request }) => {
    bodies.push(await request.json());
    return HttpResponse.json({ requestId: "request-1" }, { status: 202 });
  }));
  const onClose = vi.fn();
  const onStarted = vi.fn();
  renderWithProviders(<TenantTaskRunDialog task={createAgentTask()} onClose={onClose} onStarted={onStarted} />);
  return { bodies, onClose, onStarted };
}
const startButton = () => screen.getByRole("button", { name: "Start run" });

describe("TenantTaskRunDialog", () => {
  it("starts a run with no inputs", async () => {
    const { bodies, onStarted } = renderDialog();
    expect(screen.getByRole("dialog", { name: "Run dependency-update" })).toBeInTheDocument();
    expect(screen.getByLabelText("Request")).toHaveFocus();
    fireEvent.click(startButton());
    await waitFor(() => expect(onStarted).toHaveBeenCalledWith("request-1"));
    expect(bodies).toEqual([{}]);
  });

  it("sends the lines of the request as prompt, and the other inputs under their keys", async () => {
    const user = userEvent.setup();
    const { bodies, onStarted } = renderDialog();
    await user.type(screen.getByLabelText("Request"), "Fix the test.{enter}Add no other change.");
    await user.click(screen.getByText("More inputs"));
    await user.click(screen.getByRole("button", { name: "Add input" }));
    expect(screen.getByLabelText("Key of input 1")).toHaveFocus();
    await user.keyboard("path");
    await user.type(screen.getByLabelText("Value of input 1"), "docs");
    await user.click(screen.getByRole("button", { name: "Add input" }));
    await user.keyboard("gone");
    await user.click(screen.getByRole("button", { name: "Remove input 2" }));
    expect(screen.getByRole("button", { name: "Add input" })).toHaveFocus();
    await user.click(startButton());
    await waitFor(() => expect(onStarted).toHaveBeenCalledTimes(1));
    expect(bodies).toEqual([{ inputs: { prompt: "Fix the test.\nAdd no other change.", path: "docs" } }]);
  });

  it("names a broken limit before the send, and sends nothing", () => {
    const { bodies } = renderDialog();
    fireEvent.change(screen.getByLabelText("Request"), { target: { value: "a".repeat(MAX_INPUT_BYTES) } });
    expect(screen.getByRole("status").textContent).toBe("The inputs are 4109 bytes as JSON. The limit is 4096 bytes.");
    expect(startButton()).toBeDisabled();
    fireEvent.change(screen.getByLabelText("Request"), { target: { value: "a" } });
    expect(screen.queryByRole("status")).toBeNull();
    expect(startButton()).toBeEnabled();
    expect(bodies).toEqual([]);
  });

  it("shows the refusal of the server and keeps the text", async () => {
    const { onClose, onStarted } = renderDialog();
    server.use(http.post(RUN, () => HttpResponse.json({ error: "the agent task is at its limit of 1 running runs" }, { status: 409 })));
    fireEvent.change(screen.getByLabelText("Request"), { target: { value: "Fix it." } });
    fireEvent.click(startButton());
    expect((await screen.findByRole("alert")).textContent).toBe("the agent task is at its limit of 1 running runs");
    expect(screen.getByLabelText("Request")).toHaveValue("Fix it.");
    expect(startButton()).toBeEnabled();
    expect(onStarted).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();
  });

  it("closes on Cancel and Escape, and not on a press beside the dialog", () => {
    const { onClose } = renderDialog();
    const overlay = screen.getByRole("dialog").parentElement!;
    fireEvent.mouseDown(overlay);
    fireEvent.click(overlay);
    expect(onClose).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    fireEvent.keyDown(window, { key: "Escape" });
    expect(onClose).toHaveBeenCalledTimes(2);
  });

  it("does not close while the start is in flight", async () => {
    const { onClose, onStarted } = renderDialog();
    let release = () => {};
    server.use(http.post(RUN, async () => {
      await new Promise<void>((done) => { release = done; });
      return HttpResponse.json({ requestId: "request-2" }, { status: 202 });
    }));
    fireEvent.click(startButton());
    expect(await screen.findByRole("button", { name: "Starting…" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Cancel" })).toBeDisabled();
    fireEvent.keyDown(window, { key: "Escape" });
    expect(onClose).not.toHaveBeenCalled();
    await waitFor(() => { release(); expect(onStarted).toHaveBeenCalledWith("request-2"); });
  });
});
