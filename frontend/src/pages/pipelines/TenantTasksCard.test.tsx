import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import { renderWithProviders } from "../../test/render-utils";
import { createHandlers } from "../../test/handlers";
import { createAgentTask, TASK_RUN_ID } from "../../test/agentTaskFactories";
import TenantTasksCard from "./TenantTasksCard";

const mockFeatures = vi.fn();
vi.mock("../../context/FeaturesContext", () => ({ useFeatures: () => mockFeatures() }));

const server = setupServer();
let calls: string[] = [];
beforeAll(() => {
  server.listen();
  server.events.on("request:start", ({ request }) => { calls.push(new URL(request.url).pathname); });
});
beforeEach(() => {
  calls = [];
  mockFeatures.mockReturnValue({ agentTasks: true, secretsEngine: false });
});
afterEach(() => server.resetHandlers());
afterAll(() => server.close());

const waiting = createAgentTask({
  name: "waiting",
  status: {
    lastRun: { id: TASK_RUN_ID, trigger: "cron", state: "waiting_approval", at: "2026-12-20T10:00:00Z" },
    nextFire: "2099-01-02T03:00:00Z",
  },
});

describe("TenantTasksCard", () => {
  it("names the tasks that need a person, and links to each action", async () => {
    server.use(...createHandlers({
      agentTasks: {
        tasks: [
          createAgentTask({ status: { nextFire: "2099-01-01T03:00:00Z" } }),
          waiting,
          createAgentTask({ name: "refused", acceptance: { accepted: false, reason: "OverLimit", message: "too many" } }),
        ],
      },
    }));
    renderWithProviders(<TenantTasksCard tenant="tenant-a" />);
    expect(await screen.findByText("Agent tasks")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Open" })).toHaveAttribute("href", "/pipelines/tenant-a/tasks");
    expect(screen.getByRole("link", { name: "Review" })).toHaveAttribute(
      "href", "/pipelines/tenant-a/tasks/waiting?namespace=agents-a&tab=approvals");
    expect(screen.getByRole("link", { name: "refused" }).parentElement?.textContent).toBe("refused · OverLimit");
    expect(screen.getByText("3")).toBeInTheDocument();
    // The earliest start of all tasks shows.
    expect(screen.getByText(new Date("2099-01-01T03:00:00Z").toLocaleString())).toBeInTheDocument();
  });

  it("renders nothing for a tenant with no task", async () => {
    server.use(...createHandlers({ agentTasks: { tasks: [] } }));
    renderWithProviders(<TenantTasksCard tenant="tenant-a" />);
    await waitFor(() => expect(calls).toContain("/api/v1/pipelines/tenant-a/tasks"));
    expect(screen.queryByText("Agent tasks")).toBeNull();
  });

  it("keeps the link to the task list when the read fails", async () => {
    server.use(http.get("/api/v1/pipelines/tenant-a/tasks", () => HttpResponse.json({ error: "x" }, { status: 503 })));
    renderWithProviders(<TenantTasksCard tenant="tenant-a" />);
    expect((await screen.findByRole("alert")).textContent).toBe("The tasks could not be read.");
    expect(screen.getByRole("link", { name: "Open" })).toHaveAttribute("href", "/pipelines/tenant-a/tasks");
  });

  it.each([403, 404])("renders nothing for a reader who gets %i", async (status) => {
    server.use(http.get("/api/v1/pipelines/tenant-a/tasks", () => HttpResponse.json({ error: "x" }, { status })));
    const { queryClient } = renderWithProviders(<TenantTasksCard tenant="tenant-a" />);
    await waitFor(() => expect(queryClient.getQueryState(["agent-tasks", "tenant-a"])?.status).toBe("error"));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByText("Agent tasks")).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("renders nothing and reads nothing with the feature off", async () => {
    mockFeatures.mockReturnValue({ agentTasks: false, secretsEngine: false });
    server.use(...createHandlers({ agentTasks: { tasks: [waiting] } }));
    renderWithProviders(<TenantTasksCard tenant="tenant-a" />);
    await waitFor(() => expect(calls.length).toBeGreaterThan(0));
    expect(calls.filter((p) => p.includes("/tasks"))).toEqual([]);
    expect(screen.queryByText("Agent tasks")).toBeNull();
  });
});
