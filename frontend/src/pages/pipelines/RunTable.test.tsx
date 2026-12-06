import fs from "fs";
import path from "path";
import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import { RUN_WIDE_COLUMN } from "../../components/runs/RunRow";
import { RUN_COLUMNS, RUN_WIDE_COLUMNS, RunTable } from "./RunTable";
import styles from "./RunTable.module.css";

describe("RunTable", () => {
  it("renders the seven run columns when no head is given", () => {
    render(
      <RunTable>
        <tr>
          <td>body</td>
        </tr>
      </RunTable>,
    );
    const headers = screen.getAllByRole("columnheader").map((h) => h.textContent);
    expect(headers).toEqual([...RUN_COLUMNS]);
    expect(headers).toHaveLength(7);
  });

  it("renders the given head in place of the plain headers", () => {
    render(
      <RunTable head={<th scope="col">Only</th>}>
        <tr>
          <td>body</td>
        </tr>
      </RunTable>,
    );
    const headers = screen.getAllByRole("columnheader").map((h) => h.textContent);
    expect(headers).toEqual(["Only"]);
  });

  it("marks the Tenant and Actor headers, which a narrow table hides", () => {
    render(
      <RunTable>
        <tr>
          <td>body</td>
        </tr>
      </RunTable>,
    );
    expect(RUN_WIDE_COLUMNS).toEqual(["Tenant", "Actor"]);
    const marked = screen
      .getAllByRole("columnheader")
      .filter((h) => h.classList.contains(RUN_WIDE_COLUMN))
      .map((h) => h.textContent);
    expect(marked).toEqual(["Tenant", "Actor"]);
  });

  it("makes its frame the size container that picks the row form", () => {
    const { container } = render(
      <RunTable>
        <tr>
          <td>body</td>
        </tr>
      </RunTable>,
    );
    expect(container.querySelector("table")?.parentElement).toHaveClass(styles.frame);
    const css = fs.readFileSync(path.join(__dirname, "RunTable.module.css"), "utf-8");
    expect(css).toMatch(/\.frame \{\s*container-type: inline-size;/);
    expect(css).toMatch(/@container \(max-width: 639\.98px\) \{\s*\.table thead \{\s*display: none;/);
    expect(css).not.toMatch(/@media|min-width/);
  });
});
