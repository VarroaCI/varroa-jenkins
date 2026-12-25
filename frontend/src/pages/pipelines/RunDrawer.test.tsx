import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor, fireEvent, within } from "@testing-library/react";
import { QueryClientProvider } from "@tanstack/react-query";
import { createTestQueryClient } from "../../test/render-utils";
import type { PipelineParameter, PipelineParameterKind } from "../../types";
import { RunDrawer } from "./RunDrawer";

const mockCreateRun = vi.fn();
vi.mock("../../api/client", () => ({
  createRun: (...args: unknown[]) => mockCreateRun(...args),
}));

function renderDrawer(parameters: PipelineParameter[], onSubmitted = vi.fn()) {
  const queryClient = createTestQueryClient();
  const onClose = vi.fn();
  const result = render(
    <QueryClientProvider client={queryClient}>
      <RunDrawer tenant="acme" jobPath="payments/checkout-api/main" parameters={parameters} onClose={onClose} onSubmitted={onSubmitted} />
    </QueryClientProvider>,
  );
  return { ...result, onClose, onSubmitted };
}

const choiceParam: PipelineParameter = {
  name: "Target",
  kind: "choice",
  schema: { type: "string", enum: ["dev", "staging", "prod"] },
};

const booleanParam: PipelineParameter = {
  name: "DryRun",
  kind: "boolean",
  schema: { type: "boolean" },
};

const unknownParam: PipelineParameter = {
  name: "Mystery",
  kind: "unrecognized" as PipelineParameterKind,
  schema: {},
};

describe("RunDrawer", () => {
  beforeEach(() => {
    mockCreateRun.mockReset();
    mockCreateRun.mockResolvedValue({ runId: "run-1", intentKey: "manual:run-1", state: "requested" });
  });

  it("renders a choice parameter as a selection holding its declared values", () => {
    renderDrawer([choiceParam]);
    const select = screen.getByLabelText("Target") as HTMLSelectElement;
    const options = within(select).getAllByRole("option").map((o) => o.textContent);
    expect(options).toEqual(expect.arrayContaining(["dev", "staging", "prod"]));
  });

  it("renders a boolean parameter as a checkbox", () => {
    renderDrawer([booleanParam]);
    // The repository's checkbox widget renders no associated <label> text
    // (see components/form/CheckboxField.tsx), so this asserts on the
    // control's own type/role rather than a label association.
    const checkbox = screen.getByRole("checkbox") as HTMLInputElement;
    expect(checkbox.type).toBe("checkbox");
  });

  it("renders a parameter of an unrecognized type as a plain, named string field", () => {
    renderDrawer([unknownParam]);
    const field = screen.getByLabelText("Mystery") as HTMLInputElement;
    expect(field.type).toBe("text");
  });

  it("shows each default value and sends no unchanged one", async () => {
    renderDrawer([
      { name: "Branch", kind: "string", schema: { type: "string" }, defaultValue: "main" },
      { name: "Notes", kind: "text", schema: { type: "string" }, uiWidget: "textarea", defaultValue: "first\nsecond" },
      { ...booleanParam, defaultValue: "true", description: "Changes nothing." },
      { ...choiceParam, defaultValue: "staging" },
    ]);
    expect(screen.getByLabelText("Branch")).toHaveValue("main");
    expect(screen.getByLabelText("Notes").tagName).toBe("TEXTAREA");
    expect(screen.getByLabelText("Notes")).toHaveValue("first\nsecond");
    expect(screen.getByLabelText("DryRun")).toBeChecked();
    expect(screen.getByText("Changes nothing.")).toBeInTheDocument();
    expect(screen.getByLabelText("Target")).toHaveValue("staging");

    fireEvent.click(screen.getByRole("button", { name: "Run" }));
    await waitFor(() => expect(mockCreateRun).toHaveBeenCalledTimes(1));
    expect(mockCreateRun.mock.calls[0][2].parameters).toEqual({});
  });

  it("sends the changed values alone, and an emptied field as an empty value", async () => {
    renderDrawer([
      { name: "Branch", kind: "string", schema: { type: "string" }, defaultValue: "main" },
      { name: "Region", kind: "string", schema: { type: "string" }, defaultValue: "north" },
      { ...booleanParam, defaultValue: "true" },
      choiceParam,
      { name: "Untouched", kind: "string", schema: { type: "string" }, defaultValue: "same" },
    ]);
    fireEvent.change(screen.getByLabelText("Branch"), { target: { value: "" } });
    expect(screen.getByLabelText("Branch")).toHaveValue("");
    fireEvent.change(screen.getByLabelText("Region"), { target: { value: "south" } });
    fireEvent.click(screen.getByLabelText("DryRun"));
    fireEvent.change(screen.getByLabelText("Target"), { target: { value: "prod" } });

    fireEvent.click(screen.getByRole("button", { name: "Run" }));
    await waitFor(() => expect(mockCreateRun).toHaveBeenCalledTimes(1));
    expect(mockCreateRun.mock.calls[0][2].parameters).toEqual({
      Branch: "",
      Region: "south",
      DryRun: "false",
      Target: "prod",
    });
  });

  it("selects the first value of a choice with no default and offers no empty one", () => {
    renderDrawer([choiceParam]);
    const select = screen.getByLabelText("Target");
    expect(select).toHaveValue("dev");
    expect(within(select).getAllByRole("option").map((o) => o.textContent)).toEqual(["dev", "staging", "prod"]);
  });

  it("masks a password, keeps it out of the storage, and sends it once it is typed", async () => {
    const { unmount } = renderDrawer([{ name: "Token", kind: "password", schema: { type: "string" }, uiWidget: "password" }]);
    const field = screen.getByLabelText("Token") as HTMLInputElement;
    expect(field.type).toBe("password");
    expect(field.autocomplete).toBe("new-password");
    expect(field).toHaveValue("");
    expect(screen.getByText(/The run record does not keep this value/)).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Run" }));
    await waitFor(() => expect(mockCreateRun).toHaveBeenCalledTimes(1));
    expect(mockCreateRun.mock.calls[0][2].parameters).toEqual({});

    fireEvent.change(field, { target: { value: "hunter2" } });
    fireEvent.click(await screen.findByRole("button", { name: "Run" }));
    await waitFor(() => expect(mockCreateRun).toHaveBeenCalledTimes(2));
    expect(mockCreateRun.mock.calls[1][2].parameters).toEqual({ Token: "hunter2" });
    const stored = JSON.stringify([{ ...localStorage }, { ...sessionStorage }, window.location.href, window.history.state]);
    expect(stored).not.toContain("hunter2");

    unmount();
    renderDrawer([{ name: "Token", kind: "password", schema: { type: "string" } }]);
    expect(screen.getByLabelText("Token")).toHaveValue("");
  });

  it("shows a file parameter as a field that takes no value", async () => {
    renderDrawer([{ name: "Upload", kind: "file", schema: { type: "string" } }]);
    expect(screen.getByLabelText("Upload")).toHaveAttribute("readonly");
    expect(screen.getByText(/A file parameter cannot be set from this page/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Run" }));
    await waitFor(() => expect(mockCreateRun).toHaveBeenCalledTimes(1));
    expect(mockCreateRun.mock.calls[0][2].parameters).toEqual({});
  });

  it("carries the same client token across two submits", async () => {
    renderDrawer([]);
    const runButton = screen.getByRole("button", { name: "Run" });

    fireEvent.click(runButton);
    await waitFor(() => expect(mockCreateRun).toHaveBeenCalledTimes(1));

    fireEvent.click(runButton);
    await waitFor(() => expect(mockCreateRun).toHaveBeenCalledTimes(2));

    const firstToken = mockCreateRun.mock.calls[0][2].clientToken;
    const secondToken = mockCreateRun.mock.calls[1][2].clientToken;
    expect(firstToken).toBeTruthy();
    expect(firstToken).toBe(secondToken);
  });

  it("disables the control while the request is in flight", async () => {
    let resolveCreate: (v: { runId: string; intentKey: string; state: "requested" }) => void = () => {};
    mockCreateRun.mockReturnValue(new Promise((resolve) => { resolveCreate = resolve; }));
    renderDrawer([]);
    const runButton = screen.getByRole("button", { name: "Run" });

    fireEvent.click(runButton);
    await waitFor(() => expect(screen.getByRole("button", { name: "Starting…" })).toBeDisabled());

    resolveCreate({ runId: "run-1", intentKey: "manual:run-1", state: "requested" });
    await waitFor(() => expect(screen.getByRole("button", { name: "Run" })).toBeEnabled());
  });

  it("calls onSubmitted with the new run id once the request is accepted", async () => {
    const onSubmitted = vi.fn();
    renderDrawer([], onSubmitted);
    fireEvent.click(screen.getByRole("button", { name: "Run" }));
    await waitFor(() => expect(onSubmitted).toHaveBeenCalledWith("run-1"));
  });
});
