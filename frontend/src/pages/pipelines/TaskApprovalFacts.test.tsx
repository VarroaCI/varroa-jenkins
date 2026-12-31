import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { TaskApprovalFacts } from "./TaskApprovalFacts";

describe("TaskApprovalFacts", () => {
  const markup = "<img src=x onerror=alert(1)>";

  it.each([
    ["open_pull_request", { Repository: markup, Base: markup, Branch: markup, Title: markup, Text: markup }],
    ["update_pull_request", { Repository: markup, Branch: markup }],
  ])("renders each value of %s as inert text", (tool, facts) => {
    render(
      <TaskApprovalFacts
        tool={tool}
        args={{ repo: markup, base: markup, branch: markup, title: markup, body: markup, commits: [{ sha: markup, subject: markup }], files: [markup], pullRequestUrl: "javascript:alert(1)" }}
      />,
    );
    const shown = Object.fromEntries(screen.getAllByRole("term").map((dt) => [dt.textContent, dt.nextElementSibling?.textContent]));
    expect(shown).toEqual({ ...facts, Size: "1 file, +0 −0 lines" });
    expect(screen.getByRole("list", { name: "Commits" }).textContent).toBe(`${markup.slice(0, 12)} ${markup}`);
    expect(screen.getByRole("list", { name: "Changed files" }).textContent).toBe(markup);
    expect(document.querySelector("img, a")).toBeNull();
  });

  it.each([undefined, null, "text", { commits: "x", files: 3, title: {} }])("shows an empty change for the arguments %j", (args) => {
    render(<TaskApprovalFacts tool="open_pull_request" args={args} />);
    expect(screen.getByText("0 commits")).toBeInTheDocument();
    expect(screen.getByText("0 changed files")).toBeInTheDocument();
  });
});
