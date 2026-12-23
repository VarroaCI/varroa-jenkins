import { describe, it, expect, vi } from "vitest";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { OverlayEditor, OverlayPreview, DiffView, OVERLAY_RESOURCES } from "./OverlayEditor";

const emptyValues = { statefulSet: "", service: "", ingress: "" };

describe("OverlayEditor", () => {
  it("renders a textarea for each overlay resource plus podOverrides", () => {
    render(
      <OverlayEditor
        values={emptyValues}
        onChange={() => {}}
        podOverridesText=""
        onPodOverridesChange={() => {}}
        fieldError={null}
      />,
    );
    for (const { label } of OVERLAY_RESOURCES) {
      expect(screen.getByLabelText(`${label} YAML`)).toBeInTheDocument();
    }
    expect(screen.getByLabelText("podOverrides YAML")).toBeInTheDocument();
  });

  it("calls onChange with the resource key when a textarea is edited", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    render(
      <OverlayEditor
        values={emptyValues}
        onChange={onChange}
        podOverridesText=""
        onPodOverridesChange={() => {}}
        fieldError={null}
      />,
    );
    await user.type(screen.getByLabelText("Service overlay YAML"), "x");
    expect(onChange).toHaveBeenCalledWith("service", "x");
  });

  it("calls onPodOverridesChange when the podOverrides textarea is edited", async () => {
    const user = userEvent.setup();
    const onPodOverridesChange = vi.fn();
    render(
      <OverlayEditor
        values={emptyValues}
        onChange={() => {}}
        podOverridesText=""
        onPodOverridesChange={onPodOverridesChange}
        fieldError={null}
      />,
    );
    await user.type(screen.getByLabelText("podOverrides YAML"), "x");
    expect(onPodOverridesChange).toHaveBeenCalledWith("x");
  });

  it("surfaces a field error scoped to the offending editor", () => {
    render(
      <OverlayEditor
        values={emptyValues}
        onChange={() => {}}
        podOverridesText=""
        onPodOverridesChange={() => {}}
        fieldError={{ field: "ingress", message: "boom" }}
      />,
    );
    expect(screen.getByText(/boom/)).toBeInTheDocument();
  });

  it("renders warnings when provided", () => {
    render(
      <OverlayEditor
        values={emptyValues}
        onChange={() => {}}
        podOverridesText=""
        onPodOverridesChange={() => {}}
        fieldError={null}
        warnings={[{ resource: "statefulSet", path: "spec.foo", message: "risky" }]}
      />,
    );
    expect(screen.getByText(/risky/)).toBeInTheDocument();
  });
});

describe("DiffView", () => {
  it("renders 'No changes.' for an empty diff", () => {
    render(<DiffView diff="" />);
    expect(screen.getByText("No changes.")).toBeInTheDocument();
  });

  it("renders diff lines", () => {
    render(<DiffView diff={"@@ -1 +1 @@\n-old\n+new"} />);
    expect(screen.getByText("-old")).toBeInTheDocument();
    expect(screen.getByText("+new")).toBeInTheDocument();
  });
});

describe("OverlayPreview", () => {
  it("names what each object was compared with", () => {
    render(
      <OverlayPreview
        preview={{
          merged: { statefulSet: "a", service: "b" },
          diff: { statefulSet: "", service: "@@ -1 +1 @@\n-x: 1\n+x: 2" },
          warnings: [],
          baselineUsed: "base",
          resources: {
            statefulSet: { state: "live" },
            service: { state: "unreadable", message: "The operator cannot read the live object." },
            ingress: { state: "notBuilt", message: "A headless controller has no Ingress." },
          },
        }}
      />,
    );
    expect(screen.getByText("Compared with the live object.")).toBeInTheDocument();
    expect(screen.getByRole("alert")).toHaveTextContent(
      "The operator cannot read the live object. This diff compares with the object without overlays.",
    );
    expect(screen.getByText("+x: 2")).toBeInTheDocument();
    expect(screen.getByText("A headless controller has no Ingress.")).toBeInTheDocument();
    // The StatefulSet did not change. The Ingress has no diff at all.
    expect(screen.getAllByText("No changes.")).toHaveLength(1);
  });

  it("names the base baseline and leaves out an object with no entry", () => {
    render(
      <OverlayPreview
        preview={{
          merged: { service: "b" },
          diff: { service: "" },
          warnings: [],
          baselineUsed: "base",
          resources: { service: { state: "base" } },
        }}
      />,
    );
    expect(screen.getByText("Compared with the object without overlays.")).toBeInTheDocument();
    expect(screen.queryByText("Ingress")).not.toBeInTheDocument();
  });
});
