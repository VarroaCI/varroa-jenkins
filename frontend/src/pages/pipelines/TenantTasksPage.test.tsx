import { afterAll, afterEach, beforeAll, describe, expect, it } from "vitest";
import { screen, within } from "@testing-library/react";
import { Route, Routes } from "react-router-dom";
import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import { renderWithProviders } from "../../test/render-utils";
import { createHandlers } from "../../test/handlers";
import { createAgentTask, TASK_RUN_ID } from "../../test/agentTaskFactories";
import type { AgentTask } from "../../types/agentTask";
import TenantTasksPage from "./TenantTasksPage";

const server = setupServer();
beforeAll(() => server.listen());
afterEach(() => server.resetHandlers());
afterAll(() => server.close());

function renderList(tasks: AgentTask[]) {
  server.use(...createHandlers({ agentTasks: { tasks } }));
  return renderWithProviders(
    <Routes><Route path="/pipelines/:tenant/tasks" element={<TenantTasksPage />} /></Routes>,
    { route: "/pipelines/tenant-a/tasks" },
  );
}

describe("TenantTasksPage", () => {
  it("shows a task that needs a person first, with its reason and its action", async () => {
    renderList([
      createAgentTask({ name: "healthy", status: { nextFire: "2099-01-01T03:00:00Z" } }),
      createAgentTask({
        name: "waiting",
        status: { lastRun: { id: TASK_RUN_ID, trigger: "cron", state: "waiting_approval", at: "2026-12-20T10:00:00Z" } },
      }),
      createAgentTask({
        name: "refused",
        namespace: "agents-b",
        spec: { ...createAgentTask().spec, enabled: false },
        acceptance: { accepted: false, reason: "NameConflict", message: "an older task holds this name" },
      }),
    ]);
    const table = await screen.findByRole("table");
    const rows = within(table).getAllByRole("row").slice(1);
    expect(rows.map((r) => within(r).getAllByRole("link")[0].textContent)).toEqual(["waiting", "refused", "healthy"]);

    expect(within(rows[0]).getByRole("link", { name: "Review" })).toHaveAttribute(
      "href", "/pipelines/tenant-a/tasks/waiting?namespace=agents-a&tab=approvals");
    expect(within(rows[1]).getByText("No: NameConflict")).toBeInTheDocument();
    expect(within(rows[1]).getByText("an older task holds this name")).toBeInTheDocument();
    expect(within(rows[1]).getAllByRole("cell")[3].textContent).toBe("No");
    // Two namespaces can hold one task name, so the link names the namespace.
    expect(within(rows[1]).getByRole("link", { name: "refused" })).toHaveAttribute(
      "href", "/pipelines/tenant-a/tasks/refused?namespace=agents-b");
    expect(within(rows[2]).getByText("Cron: 0 3 * * * (UTC)")).toBeInTheDocument();
    expect(within(rows[2]).getByText("None yet")).toBeInTheDocument();
    expect(within(rows[2]).getByText(new Date("2099-01-01T03:00:00Z").toLocaleString())).toBeInTheDocument();
    expect(table.parentElement?.className).toMatch(/tableScroll/);
  });

  it("states that the tenant has no task", async () => {
    renderList([]);
    expect(await screen.findByText("No agent tasks yet.")).toBeInTheDocument();
  });

  it("shows the not-found page for a tenant that the caller cannot read", async () => {
    server.use(http.get("/api/v1/pipelines/:tenant/tasks", () => HttpResponse.json({ error: "not found" }, { status: 404 })));
    renderWithProviders(
      <Routes><Route path="/pipelines/:tenant/tasks" element={<TenantTasksPage />} /></Routes>,
      { route: "/pipelines/tenant-a/tasks" },
    );
    expect(await screen.findByRole("heading", { name: "Not found" })).toBeInTheDocument();
  });
});
