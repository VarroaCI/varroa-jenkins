import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { act, screen, waitFor } from "@testing-library/react";
import { delay, http, HttpResponse } from "msw";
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
    expect(await screen.findByRole("link", { name: "Review" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 2, name: "Agent tasks" })).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Open" })).toHaveAttribute("href", "/pipelines/tenant-a/tasks");
    expect(screen.getByRole("link", { name: "Review" })).toHaveAttribute(
      "href", "/pipelines/tenant-a/tasks/waiting?namespace=agents-a&tab=approvals");
    expect(screen.getByRole("link", { name: "refused" }).parentElement?.textContent).toBe("refused · OverLimit");
    expect(screen.getByText("3")).toBeInTheDocument();
    // The earliest start of all tasks shows.
    expect(screen.getByText(new Date("2099-01-01T03:00:00Z").toLocaleString())).toBeInTheDocument();
  });

  it("links the task list of a tenant with no task", async () => {
    server.use(...createHandlers({ agentTasks: { tasks: [] } }));
    renderWithProviders(<TenantTasksCard tenant="tenant-a" />);
    expect(await screen.findByText("No agent tasks yet.")).toBeInTheDocument();
    expect(calls).toContain("/api/v1/pipelines/tenant-a/tasks");
    expect(screen.getByRole("link", { name: "Open" })).toHaveAttribute("href", "/pipelines/tenant-a/tasks");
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
    await waitFor(() => expect(queryClient.getQueryState(["agent-tasks", "tenant-a", "home"])?.data).toBeNull());
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByText("Agent tasks")).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it.each([403, 404])("removes the tasks of an earlier read when a poll gets %i, and stops the poll", async (status) => {
    server.use(...createHandlers({ agentTasks: { tasks: [waiting] } }));
    const { queryClient } = renderWithProviders(<TenantTasksCard tenant="tenant-a" />);
    await screen.findByRole("link", { name: "Review" });
    server.use(http.get("/api/v1/pipelines/tenant-a/tasks", () => HttpResponse.json({ error: "x" }, { status })));
    await act(() => queryClient.refetchQueries({ queryKey: ["agent-tasks", "tenant-a"] }));
    await waitFor(() => expect(screen.queryByText("Agent tasks")).toBeNull());
    const options = queryClient.getQueryCache().find({ queryKey: ["agent-tasks", "tenant-a", "home"] })!;
    const interval = (options.observers[0].options.refetchInterval as (q: typeof options) => number | false)(options);
    expect(interval).toBe(false);
  });

  it("stays hidden after a first 404 while a new read is pending, and shows after a success", async () => {
    let answer = () => HttpResponse.json({ error: "x" }, { status: 404 });
    let wait = 0;
    server.use(http.get("/api/v1/pipelines/tenant-a/tasks", async () => {
      await delay(wait);
      return answer();
    }));
    const { queryClient } = renderWithProviders(<TenantTasksCard tenant="tenant-a" />);
    const state = () => queryClient.getQueryState(["agent-tasks", "tenant-a", "home"]);
    await waitFor(() => expect(screen.queryByText("Agent tasks")).toBeNull());
    wait = 100;
    act(() => { void queryClient.refetchQueries({ queryKey: ["agent-tasks", "tenant-a"] }); });
    await waitFor(() => expect(state()?.fetchStatus).toBe("fetching"));
    await act(() => delay(20));
    expect(state()?.fetchStatus).toBe("fetching");
    expect(screen.queryByText("Agent tasks")).toBeNull();
    await waitFor(() => expect(state()?.fetchStatus).toBe("idle"));
    expect(screen.queryByText("Agent tasks")).toBeNull();
    answer = () => HttpResponse.json({ items: [waiting] });
    await act(() => queryClient.refetchQueries({ queryKey: ["agent-tasks", "tenant-a"] }));
    expect(await screen.findByRole("link", { name: "Review" })).toBeInTheDocument();
  });

  it("shows the failure and no task of an earlier read when a poll gets 503", async () => {
    server.use(...createHandlers({ agentTasks: { tasks: [waiting] } }));
    const { queryClient } = renderWithProviders(<TenantTasksCard tenant="tenant-a" />);
    await screen.findByRole("link", { name: "Review" });
    server.use(http.get("/api/v1/pipelines/tenant-a/tasks", () => HttpResponse.json({ error: "x" }, { status: 503 })));
    await act(() => queryClient.refetchQueries({ queryKey: ["agent-tasks", "tenant-a"] }));
    expect((await screen.findByRole("alert")).textContent).toBe("The tasks could not be read.");
    expect(screen.queryByRole("link", { name: "Review" })).toBeNull();
    expect(screen.getByRole("link", { name: "Open" })).toBeInTheDocument();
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
