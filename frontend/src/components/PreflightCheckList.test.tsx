import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import { PreflightCheckList } from "./PreflightCheckList";

describe("PreflightCheckList", () => {
  it("renders nothing for an empty list", () => {
    const { container } = render(<PreflightCheckList checks={[]} />);
    expect(container).toBeEmptyDOMElement();
  });

  it("renders id and message with the pass, warn, and fail marks", () => {
    render(
      <PreflightCheckList
        checks={[
          { id: "name", status: "pass", message: "free" },
          { id: "ingress-host", status: "warn", message: "host claimed" },
          { id: "quota", status: "fail", message: "exceeds remaining 1" },
        ]}
      />,
    );
    expect(screen.getByText("name: free")).toBeInTheDocument();
    expect(screen.getByText("ingress-host: host claimed")).toBeInTheDocument();
    expect(screen.getByText("quota: exceeds remaining 1")).toBeInTheDocument();
    expect(screen.getByText("✓")).toBeInTheDocument();
    expect(screen.getByText("!")).toBeInTheDocument();
    expect(screen.getByText("✗")).toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });
});
