import { describe, expect, it } from "vitest";
import { render, screen } from "@testing-library/react";
import { ApprovalPill } from "./ApprovalPill";

describe("ApprovalPill", () => {
  it("names each change that waits", () => {
    render(<ApprovalPill approvals={["configuration", "plugins"]} />);
    expect(screen.getByText("Approval needed: configuration, plugins")).toBeInTheDocument();
  });

  it.each([[undefined], [[]]])("shows nothing for %j", (approvals) => {
    const { container } = render(<ApprovalPill approvals={approvals} />);
    expect(container).toBeEmptyDOMElement();
  });
});
