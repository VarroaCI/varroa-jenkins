import fs from "fs";
import path from "path";
import { describe, it, expect, vi } from "vitest";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import type { FleetRunRow } from "../../types";
import { RunRow } from "./RunRow";
import { RunFoldRow } from "./RunFoldRow";
import { DUPLICATE_RUN_NOTE } from "./runGlyph";
import styles from "./RunRow.module.css";

const NOW = Date.parse("2026-10-30T12:00:00Z");

function row(over: Partial<FleetRunRow> = {}): FleetRunRow {
  return {
    runId: "0192f",
    status: "COMPLETED",
    result: "SUCCESS",
    cluster: "core",
    tenant: "pay",
    tenantFolder: "pay",
    jobPath: "pay/api",
    buildNumber: 42,
    actor: "nate",
    branch: "main",
    changeSummary: "Fix the parser",
    trigger: { kind: "push", label: "Push" },
    pendingInput: false,
    canWrite: true,
    createdAt: new Date(NOW - 600_000).toISOString(),
    ...over,
  };
}

function renderRow(run: FleetRunRow, handlers = { onRerun: vi.fn(), onCancel: vi.fn() }) {
  return render(
    <MemoryRouter>
      <table>
        <tbody>
          <RunRow run={run} now={NOW} localCluster="core" onRerun={handlers.onRerun} onCancel={handlers.onCancel} />
        </tbody>
      </table>
    </MemoryRouter>,
  );
}

describe("RunRow", () => {
  it("links the title to the build page", () => {
    renderRow(row());
    expect(screen.getByRole("link", { name: "Fix the parser" })).toHaveAttribute(
      "href",
      "/pipelines/pay/pay%2Fapi/0192f",
    );
  });

  it("links a run with no commit subject by its job and build number", () => {
    renderRow(row({ changeSummary: undefined }));
    expect(screen.getByRole("link", { name: "api #42" })).toBeInTheDocument();
  });

  it("shows no actor text for an unknown actor", () => {
    renderRow(row({ actor: "unknown" }));
    expect(screen.queryByText("unknown")).not.toBeInTheDocument();
  });

  it("names the state in the status cell", () => {
    renderRow(row());
    expect(screen.getByLabelText("Passed")).toBeInTheDocument();
  });

  it("shows the cluster chip only for a run on another cluster", () => {
    renderRow(row({ cluster: "edge" }));
    expect(screen.getByText("edge")).toBeInTheDocument();
  });

  it("shows no cluster chip for a local run", () => {
    renderRow(row({ cluster: "core" }));
    expect(screen.queryByText("core")).not.toBeInTheDocument();
  });

  it("shows Cancel only for a writable running run", async () => {
    const user = userEvent.setup();
    renderRow(row({ status: "RUNNING", result: undefined }));
    await user.click(screen.getByRole("button", { name: /Actions for/ }));
    expect(screen.getByRole("menuitem", { name: "Cancel" })).toBeInTheDocument();
    expect(screen.queryByRole("menuitem", { name: "Re-run" })).not.toBeInTheDocument();
  });

  it("shows Re-run only for a writable completed run", async () => {
    const user = userEvent.setup();
    renderRow(row());
    await user.click(screen.getByRole("button", { name: /Actions for/ }));
    expect(screen.getByRole("menuitem", { name: "Re-run" })).toBeInTheDocument();
    expect(screen.queryByRole("menuitem", { name: "Cancel" })).not.toBeInTheDocument();
  });

  it("marks a duplicate run Duplicate, with its note, and offers Re-run but no Cancel", async () => {
    const user = userEvent.setup();
    renderRow(row({ status: "DUPLICATE", result: undefined, buildNumber: undefined, durationMs: undefined }));
    const mark = screen.getByRole("img", { name: "Duplicate" });
    expect(mark).toHaveAttribute("title", DUPLICATE_RUN_NOTE);
    expect(screen.queryByText(/queued|running/)).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: /Actions for/ }));
    expect(screen.getByRole("menuitem", { name: "Re-run" })).toBeInTheDocument();
    expect(screen.queryByRole("menuitem", { name: "Cancel" })).not.toBeInTheDocument();
  });

  it("keeps the Duplicate mark for a duplicate run that stores a result", () => {
    renderRow(row({ status: "DUPLICATE", result: "ABORTED" }));
    expect(screen.getByRole("img", { name: "Duplicate" })).toBeInTheDocument();
    expect(screen.queryByRole("img", { name: "Aborted" })).not.toBeInTheDocument();
  });

  it("hides every write action when canWrite is false", async () => {
    const user = userEvent.setup();
    renderRow(row({ canWrite: false }));
    await user.click(screen.getByRole("button", { name: /Actions for/ }));
    expect(screen.getByRole("menuitem", { name: "Open" })).toBeInTheDocument();
    expect(screen.queryByRole("menuitem", { name: "Re-run" })).not.toBeInTheDocument();
    expect(screen.queryByRole("menuitem", { name: "Cancel" })).not.toBeInTheDocument();
  });

  it("calls onRerun with the row", async () => {
    const user = userEvent.setup();
    const handlers = { onRerun: vi.fn(), onCancel: vi.fn() };
    const r = row();
    renderRow(r, handlers);
    await user.click(screen.getByRole("button", { name: /Actions for/ }));
    await user.click(screen.getByRole("menuitem", { name: "Re-run" }));
    expect(handlers.onRerun).toHaveBeenCalledWith(r);
  });
});

describe("RunRow phone layout", () => {
  const css = fs.readFileSync(path.join(__dirname, "RunRow.module.css"), "utf-8");
  const phone = css.slice(css.indexOf("@media (max-width: 639.98px)"));

  it("resets each stacked cell with a selector that outranks the shared cell rule", () => {
    expect(phone).toMatch(/tr\.row > td \{[^}]*padding: 0;[^}]*border: 0;/);
    expect(phone).not.toMatch(/\n\s*\.row td \{/);
  });

  it("hides an empty stacked cell", () => {
    expect(phone).toMatch(/tr\.row > td:empty \{[^}]*display: none;/);
  });

  it("wraps the stacked row in two lines with the glyph and the kebab in the corners of the first line", () => {
    expect(phone).toMatch(/table tr\.row \{[^}]*display: flex;[^}]*flex-wrap: wrap;/);
    expect(phone).toMatch(/tr\.row > td\.statusCell \{[^}]*position: absolute;/);
    expect(phone).toMatch(/tr\.row > td\.runCell \{[^}]*flex: 1 1 100%;/);
    expect(phone).toMatch(/tr\.row\.hasMenu > td\.runCell \{[^}]*padding-right: 3rem;/);
    expect(phone).toMatch(/\.kebabWrap \{[^}]*position: absolute;/);
  });

  it("starts the second line with Started and Duration", () => {
    expect(phone).toMatch(
      /tr\.row > td\.tenantCell,\s*tr\.row > td\.actorCell,\s*tr\.row > td\.branchCell \{[^}]*order: 1;/,
    );
    expect(phone).not.toMatch(/td\.(startedCell|durationCell)[^{]*\{[^}]*order:/);
  });

  it("keeps each row action at least 44 px high", () => {
    expect(phone).toMatch(/\.kebab \{[^}]*width: 2\.75rem;[^}]*height: 2\.75rem;/);
    expect(phone).toMatch(/\.menuItem \{[^}]*min-height: 2\.75rem;/);
  });

  it("wraps a long word, so the run table does not scroll sideways", () => {
    expect(phone).toMatch(/tr\.row > td \{[^}]*overflow-wrap: anywhere;/);
    expect(phone).toMatch(/\.title,\s*\.second,\s*\.foldToggle,\s*\.chip \{[^}]*overflow-wrap: anywhere;/);
  });

  it("hides the tenant name, a tenant cell with no chip, and the actor cell of a run row", () => {
    expect(phone).toMatch(/\.tenantName \{\s*display: none;/);
    expect(phone).toMatch(/tr\.row > td\.tenantOnly \{\s*display: none;/);
    expect(phone).toMatch(/tr\.row > td\.actorInLine \{\s*display: none;/);
  });

  it("names the tenant in the run line of both title forms", () => {
    const { container, unmount } = renderRow(row());
    expect(container.querySelector(`.${styles.second}`)).toHaveTextContent(/^pay \/ api #42: Push by nate$/);
    unmount();
    const jobTitle = renderRow(row({ changeSummary: undefined }));
    expect(jobTitle.container.querySelector(`.${styles.second}`)).toHaveTextContent(/^pay: Push by nate$/);
  });

  it("marks the tenant cell of a local run, so the stacked row hides it", () => {
    const { container } = renderRow(row({ cluster: "core" }));
    const cell = container.querySelector(`.${styles.tenantCell}`);
    expect(cell).toHaveClass(styles.tenantOnly);
    expect(cell).toHaveTextContent("pay");
  });

  it("keeps the tenant cell of a run on another cluster, so the stacked row shows its cluster chip", () => {
    const { container } = renderRow(row({ cluster: "edge" }));
    const cell = container.querySelector(`.${styles.tenantCell}`);
    expect(cell).not.toHaveClass(styles.tenantOnly);
    expect(cell?.querySelector(`.${styles.chip}`)).toHaveTextContent("edge");
  });

  it("marks the actor cell of a run row, because the run line names the actor", () => {
    const { container } = renderRow(row());
    expect(container.querySelector(`.${styles.actorCell}`)).toHaveClass(styles.actorInLine);
  });

  it("renders the actor and branch cells empty for a machine run with no branch", () => {
    const { container } = renderRow(row({ actor: "timer", branch: undefined }));
    expect(container.querySelector(`.${styles.actorCell}`)).toBeEmptyDOMElement();
    expect(container.querySelector(`.${styles.branchCell}`)).toBeEmptyDOMElement();
  });

  it("shows the start age once for a completed run", () => {
    const { container } = renderRow(
      row({ startedAt: new Date(NOW - 3_600_000).toISOString(), durationMs: 75_000 }),
    );
    expect(container.textContent?.match(/1h ago/g)).toHaveLength(1);
    expect(screen.getByText("1m 15s")).toBeInTheDocument();
  });
});

describe("RunFoldRow phone layout", () => {
  const runs = [
    { runId: "r2", buildNumber: 8 },
    { runId: "r1", buildNumber: 7 },
  ].map((over) => ({
    runId: over.runId,
    status: "COMPLETED",
    result: "SUCCESS",
    cluster: "core",
    tenant: "pay",
    tenantFolder: "pay",
    jobPath: "pay/nightly",
    buildNumber: over.buildNumber,
    actor: "nate",
    trigger: { kind: "manual", label: "Manual" },
    pendingInput: false,
    canWrite: true,
    createdAt: new Date(NOW - 600_000).toISOString(),
    durationMs: 5_000,
  })) as FleetRunRow[];

  function renderFold(localCluster: string) {
    return render(
      <table>
        <tbody>
          <RunFoldRow runs={runs} now={NOW} localCluster={localCluster} expanded={false} onToggle={vi.fn()} />
        </tbody>
      </table>,
    );
  }

  it("names the tenant in the run line and marks a local tenant cell", () => {
    const { container } = renderFold("core");
    expect(container.querySelector(`.${styles.second}`)).toHaveTextContent(/^pay · all passed · #7–#8$/);
    expect(container.querySelector(`.${styles.tenantCell}`)).toHaveClass(styles.tenantOnly);
  });

  it("keeps the cluster chip of a fold on another cluster", () => {
    const { container } = renderFold("edge");
    const cell = container.querySelector(`.${styles.tenantCell}`);
    expect(cell).not.toHaveClass(styles.tenantOnly);
    expect(cell?.querySelector(`.${styles.chip}`)).toHaveTextContent("core");
  });

  it("keeps the actor cell, because the fold line does not name the actor", () => {
    const { container } = renderFold("core");
    const cell = container.querySelector(`.${styles.actorCell}`);
    expect(cell).toHaveTextContent("nate");
    expect(cell).not.toHaveClass(styles.actorInLine);
  });
});
