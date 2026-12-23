import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import { createTestQueryClient, renderWithProviders } from "../test/render-utils";
import { createHandlers } from "../test/handlers";
import { createAgentTask } from "../test/agentTaskFactories";
import type { AgentTask } from "../types/agentTask";
import type { Permissions } from "../types/auth";
import { AgentsTasksTab } from "./AgentsTasksTab";

const server = setupServer();
let grants: { path: string; body: unknown }[] = [];
let listReads = 0;
beforeAll(() => {
  server.listen();
  server.events.on("request:start", async ({ request }) => {
    const path = new URL(request.url).pathname;
    if (request.method === "PUT") grants.push({ path, body: await request.clone().json() });
    if (path === "/api/v1/agents/tasks") listReads += 1;
  });
});
beforeEach(() => {
  grants = [];
  listReads = 0;
});
afterEach(() => {
  server.resetHandlers();
  vi.restoreAllMocks();
});
afterAll(() => server.close());

const OPERATOR = { global: { agenttasks: { unattended: true } }, scopes: [] } as unknown as Permissions;
const READER = { global: { agentsessions: { read: true } }, scopes: [] } as unknown as Permissions;

function renderTab(tasks: AgentTask[], permissions = OPERATOR) {
  server.use(...createHandlers({ agentTasks: { tasks }, permissions: permissions as never }));
  const queryClient = createTestQueryClient();
  return renderWithProviders(<AgentsTasksTab />, { permissions, queryClient });
}

const granted = createAgentTask({
  name: "granted",
  unattended: { requested: ["run_pipeline"], granted: ["run_pipeline"], reason: "Granted" },
});

describe("AgentsTasksTab", () => {
  it("lists the requested writes and the grant state, and shows a request first", async () => {
    renderTab([granted, createAgentTask({ unattended: { requested: ["pull_request"], granted: [], reason: "SpecChanged" } })]);
    const rows = (await screen.findAllByRole("row")).slice(1);
    expect(within(rows[0]).getByRole("link")).toHaveAttribute(
      "href", "/pipelines/tenant-a/tasks/dependency-update?namespace=agents-a");
    expect(rows[0].textContent).toContain("pull_request");
    expect(rows[0].textContent).toContain("The task changed after the grant");
    expect(rows[1].textContent).toContain("Granted: run_pipeline");
    expect(screen.getByRole("table").parentElement?.className).toMatch(/tableScroll/);
  });

  it("hides the grant control without agenttasks:unattended", async () => {
    renderTab([granted, createAgentTask()], READER);
    expect(await screen.findByText("agents-a/granted")).toBeInTheDocument();
    expect(screen.queryByRole("button")).toBeNull();
  });

  it("shows the spec before it grants, and sends the hash of the reviewed row", async () => {
    const reviewed = createAgentTask();
    const { queryClient } = renderTab([reviewed]);
    fireEvent.click(await screen.findByRole("button", { name: "Grant" }));
    const dialog = screen.getByRole("alertdialog", { name: "Review the grant" });
    expect(within(dialog).getByText(/without approval/)).toHaveFocus();
    expect(dialog.textContent).toContain(reviewed.spec.image);
    expect(dialog.textContent).toContain("pull_request");
    expect(dialog.textContent).toContain("A run for a pull request from a fork holds no granted write and opens no pull request.");
    expect(grants).toEqual([]);

    // A background read brings another spec. The review keeps the row that it shows.
    queryClient.setQueryData(["agent-tasks-all"], {
      items: [createAgentTask({
        specHash: "hash-2",
        spec: { ...reviewed.spec, image: "registry.example/other@sha256:1" },
        unattended: { requested: ["pull_request", "run_pipeline"], granted: [], reason: "NotGranted" },
      })],
    });
    expect(await screen.findByText("pull_request, run_pipeline")).toBeInTheDocument();
    expect(dialog.textContent).toContain(reviewed.spec.image);
    fireEvent.click(within(dialog).getByRole("button", { name: "Confirm grant" }));
    await waitFor(() => expect(grants).toEqual([{
      path: "/api/v1/agents/tasks/agents-a/dependency-update/unattended",
      body: { tools: ["pull_request"], specHash: "hash-1" },
    }]));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  });

  it("asks for a new read when the task changed", async () => {
    renderTab([createAgentTask()]);
    server.use(http.put("/api/v1/agents/tasks/:namespace/:name/unattended", () =>
      HttpResponse.json({ error: "the task or its Tenant changed after the read" }, { status: 409 })));
    fireEvent.click(await screen.findByRole("button", { name: "Grant" }));
    const before = listReads;
    fireEvent.click(screen.getByRole("button", { name: "Confirm grant" }));
    expect((await screen.findByRole("alert")).textContent).toBe("The task changed. Read it again.");
    expect(screen.queryByRole("alertdialog")).toBeNull();
    await waitFor(() => expect(listReads).toBeGreaterThan(before));
  });

  it("revokes after a confirmation with an empty list", async () => {
    const confirm = vi.spyOn(window, "confirm").mockReturnValueOnce(false).mockReturnValue(true);
    renderTab([granted]);
    const revoke = await screen.findByRole("button", { name: "Revoke" });
    fireEvent.click(revoke);
    expect(grants).toEqual([]);
    fireEvent.click(revoke);
    await waitFor(() => expect(grants.map((g) => g.body)).toEqual([{ tools: [], specHash: "hash-1" }]));
    expect(confirm).toHaveBeenCalledTimes(2);
  });

  it("offers no grant for a task whose Tenant is gone", async () => {
    renderTab([createAgentTask({ acceptance: { accepted: false, reason: "TenantDeleted", message: "gone" } })]);
    expect(await screen.findByText("No: TenantDeleted")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Grant" })).toBeNull();
    // The Tenant routes do not show this task, so its page does not exist.
    expect(screen.queryByRole("link")).toBeNull();
  });
});
