// The feature gate of the agent task routes, through the real route table. With
// the feature off, a task address is the address of a job named tasks. While the
// feature is not known, a task address calls no task route and no job route.
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { http, HttpResponse, delay } from "msw";
import { setupServer } from "msw/node";
import App, { queryClient } from "./App";
import { createHandlers } from "./test/handlers";
import { createAgentTask } from "./test/agentTaskFactories";
import { installMockEventSource } from "./test/mockEventSource";

const server = setupServer();
installMockEventSource();

let calls: string[] = [];
beforeAll(() => {
  server.listen({ onUnhandledRequest: ({ url }) => { calls.push(new URL(url).pathname); } });
  server.events.on("request:start", ({ request }) => { calls.push(new URL(request.url).pathname); });
});
beforeEach(() => {
  calls = [];
  queryClient.clear();
  localStorage.setItem("varroa_id_token", "test-token");
});
afterEach(() => {
  cleanup();
  server.resetHandlers();
  localStorage.clear();
});
afterAll(() => server.close());

/** taskCalls answers the calls of the task routes. The job read of a job named tasks is not one. */
const taskCalls = () => calls.filter((path) => /^\/api\/v1\/(pipelines\/[^/]+|agents)\/tasks(\/|$)/.test(path));

function open(path: string) {
  window.history.pushState({}, "", path);
  return render(<App />);
}

/** TASKS_JOB is the job read of a top-level job named tasks. */
const TASKS_JOB = {
  tenant: "tenant-a",
  tenantFolder: "tenant-a",
  jobPath: "tenant-a/tasks",
  kind: "pipeline",
  health: { bucket: "unknown", window: 10, counted: 0, passed: 0 },
  trend: [],
  last30Days: null,
  dependencies: { upstream: [], downstream: [] },
  pending: false,
};

const PATHS = ["/pipelines/tenant-a/tasks", "/pipelines/tenant-a/tasks/dependency-update?namespace=agents-a&run=r1"];

describe("the agent task routes", () => {
  it("shows the job page of a job named tasks with the feature off", async () => {
    server.use(
      http.get("/api/v1/pipelines/tenant-a/jobs/tasks", () => HttpResponse.json(TASKS_JOB)),
      http.get("/api/v1/pipelines/tenant-a/jobs/tasks/runs", () => HttpResponse.json({ items: [] })),
      ...createHandlers(),
    );
    open("/pipelines/tenant-a/tasks");
    expect(await screen.findByRole("heading", { level: 1, name: "tasks" })).toBeInTheDocument();
    expect(calls).toContain("/api/v1/pipelines/tenant-a/jobs/tasks");
    expect(taskCalls()).toEqual([]);
  });

  it("shows the build page of a job named tasks with the feature off", async () => {
    server.use(
      http.get("/api/v1/runs/x", () => HttpResponse.json({ error: "not found" }, { status: 404 })),
      ...createHandlers(),
    );
    open("/pipelines/tenant-a/tasks/x");
    expect(await screen.findByRole("heading", { level: 1, name: "Run not found" })).toBeInTheDocument();
    expect(calls).toContain("/api/v1/runs/x");
    expect(taskCalls()).toEqual([]);
  });

  it.each(PATHS)("shows a loading state and calls no task route and no job route while the features have no answer: %s", async (path) => {
    server.use(
      http.get("/api/v1/features", async () => {
        await delay("infinite");
        return HttpResponse.json({ agentTasks: true, secretsEngine: false });
      }),
      ...createHandlers(),
    );
    open(path);
    expect(await screen.findByText("Loading…")).toBeInTheDocument();
    expect(screen.queryByRole("heading", { level: 1 })).toBeNull();
    expect(taskCalls()).toEqual([]);
    expect(calls.filter((path) => /^\/api\/v1\/(pipelines|runs)\//.test(path))).toEqual([]);
  });

  it("serves the task list and the task page with the feature on", async () => {
    server.use(...createHandlers({ agentTasks: { tasks: [createAgentTask()] } }));
    const view = open("/pipelines/tenant-a/tasks");
    expect(await screen.findByRole("heading", { name: "Agent tasks · tenant-a" })).toBeInTheDocument();
    view.unmount();
    open("/pipelines/tenant-a/tasks/dependency-update?namespace=agents-a");
    expect(await screen.findByRole("heading", { name: "dependency-update · tenant-a" })).toBeInTheDocument();
  });
});
