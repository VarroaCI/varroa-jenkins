import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { Route, Routes } from "react-router-dom";
import { http, HttpResponse, type HttpHandler } from "msw";
import { setupServer } from "msw/node";
import { renderWithProviders } from "../../test/render-utils";
import { createHandlers } from "../../test/handlers";
import { installMockEventSource, MockEventSource } from "../../test/mockEventSource";
import { createAgentTask, createAgentTaskRun, createPullRequestState, createTaskApproval, createTaskSession, TASK_RUN_ID } from "../../test/agentTaskFactories";
import type { AgentTask, AgentTaskPullRequestState, AgentTaskRun } from "../../types/agentTask";
import type { AssistantApproval, AssistantSession } from "../../types/assistant";
import type { Permissions } from "../../types/auth";
import TenantTaskPage from "./TenantTaskPage";
import { RUN_REFRESH_MS, START_WAIT_MS } from "./agentTaskRuns";

const server = setupServer();
installMockEventSource();
let calls: string[] = [];
beforeAll(() => {
  server.listen();
  server.events.on("request:start", ({ request }) => {
    const url = new URL(request.url);
    calls.push(`${request.method} ${url.pathname}${url.search}`);
  });
});
beforeEach(() => { calls = []; });
afterEach(() => {
  server.resetHandlers();
  vi.restoreAllMocks();
  vi.useRealTimers();
});
afterAll(() => server.close());

const WRITER = { global: {}, scopes: [], tenants: [{ tenant: "tenant-a", jobs: [], capabilities: { pipelines: { read: true, write: true } } }] } as unknown as Permissions;
const READER = { global: {}, scopes: [], tenants: [{ tenant: "tenant-a", jobs: [], capabilities: { pipelines: { read: true } } }] } as unknown as Permissions;
const BASE = "/api/v1/pipelines/tenant-a/tasks/dependency-update";
const MARKUP = "<img src=x onerror=alert(1)> [link](https://evil.example)";

function renderTask(options: {
  task?: Partial<AgentTask>;
  runs?: AgentTaskRun[];
  approvals?: AssistantApproval[];
  pullRequests?: AgentTaskPullRequestState[];
  permissions?: Permissions;
  query?: string;
  /** handlers answer before the default ones, from the first request on. */
  handlers?: HttpHandler[];
} = {}) {
  const permissions = options.permissions ?? WRITER;
  server.use(...createHandlers({
    agentTasks: { tasks: [createAgentTask(options.task)], runs: options.runs, approvals: options.approvals, pullRequests: options.pullRequests },
    permissions: permissions as never,
  }));
  server.use(
    http.post("/api/v1/stream/ticket", () => HttpResponse.json({ ticket: "vst_test", expiresInSeconds: 30 })),
    ...(options.handlers ?? []),
  );
  return renderWithProviders(
    <Routes><Route path="/pipelines/:tenant/tasks/:task" element={<TenantTaskPage />} /></Routes>,
    { route: `/pipelines/tenant-a/tasks/dependency-update?namespace=agents-a${options.query ?? ""}`, permissions },
  );
}

describe("TenantTaskPage", () => {
  it("lists the runs with state, reason, trigger, and exit code, and names the namespace in each read", async () => {
    renderTask({
      runs: [
        createAgentTaskRun({ id: "run-skipped", state: "skipped", skipReason: "runs_day", trigger: "cron", exitCode: null }),
        createAgentTaskRun({ id: "run-failed", state: "failed", errorCode: "exit_nonzero", exitCode: 2 }),
        createAgentTaskRun({ id: "run-waits", state: "running", waitReason: "no_worker", exitCode: null, endedAt: null }),
      ],
    });
    const rows = (await screen.findAllByRole("row")).slice(1);
    expect(rows[0].textContent).toContain("Skipped · The daily run limit of the task is reached.");
    expect(rows[0].textContent).toContain("cron");
    expect(rows[1].textContent).toContain("Failed · The command failed.");
    expect(within(rows[1]).getByText("2")).toBeInTheDocument();
    expect(within(rows[1]).getByRole("link")).toHaveAttribute(
      "href", "/pipelines/tenant-a/tasks/dependency-update?namespace=agents-a&run=run-failed");
    expect(rows[2].textContent).toContain("Waiting for a free worker");
    expect(screen.getAllByRole("button", { name: "Cancel" })).toHaveLength(1);
    expect(within(rows[2]).getByRole("button", { name: "Cancel" })).toBeInTheDocument();
    expect(calls).toContain(`GET ${BASE}?namespace=agents-a`);
    expect(calls).toContain(`GET ${BASE}/runs?namespace=agents-a`);
  });

  it("states the rule of the server when two namespaces hold the task", async () => {
    renderTask({ handlers: [http.get(BASE, () => HttpResponse.json({ error: "two namespaces hold this task; set namespace" }, { status: 409 }))] });
    expect(await screen.findByText("two namespaces hold this task; set namespace", undefined, { timeout: 10_000 })).toBeInTheDocument();
  });

  it("names a missing record store", async () => {
    renderTask({ handlers: [http.get(BASE, () => HttpResponse.json({ error: "x" }, { status: 503 }))] });
    expect(await screen.findByText("Pipeline data is off", undefined, { timeout: 10_000 })).toBeInTheDocument();
  });

  it("shows no start and no cancel to a reader", async () => {
    renderTask({ runs: [createAgentTaskRun({ state: "running", endedAt: null })], permissions: READER });
    expect(await screen.findByRole("table")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Run now" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Cancel" })).toBeNull();
  });

  it("names the reason and offers no start for a task that is not accepted", async () => {
    renderTask({ task: { acceptance: { accepted: false, reason: "NameConflict", message: "an older task holds this name" } } });
    expect(await screen.findByText("Not accepted: NameConflict")).toBeInTheDocument();
    expect(screen.getByText("an older task holds this name")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Run now" })).toBeNull();
  });

  it("disables the start of a disabled task", async () => {
    renderTask({ task: { spec: { ...createAgentTask().spec, enabled: false } } });
    expect(await screen.findByRole("button", { name: "Run now" })).toBeDisabled();
  });

  it("starts a run and finds it by its request id", async () => {
    renderTask({ runs: [createAgentTaskRun({ id: "older", requestId: "request-0" })] });
    expect(await screen.findByRole("table")).toBeInTheDocument();
    server.use(http.get(`${BASE}/runs`, () => HttpResponse.json({
      items: [
        createAgentTaskRun({ id: "newest", requestId: "request-2", state: "running", endedAt: null }),
        createAgentTaskRun({ id: "mine", requestId: "request-1", state: "skipped", skipReason: "concurrency" }),
      ],
      nextCursor: "",
    })));
    fireEvent.click(screen.getByRole("button", { name: "Run now" }));
    expect(calls.filter((c) => c.startsWith("POST"))).toEqual([]);
    fireEvent.click(screen.getByRole("button", { name: "Start run" }));
    const link = await screen.findByRole("link", { name: "Open the run" });
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.getByRole("button", { name: "Run now" })).toHaveFocus();
    expect(link).toHaveAttribute("href", "/pipelines/tenant-a/tasks/dependency-update?namespace=agents-a&run=mine");
    expect(link.parentElement?.textContent).toContain("The task has too many runs at the same time.");
    // The start route takes no namespace.
    expect(calls).toContain(`POST ${BASE}/run`);
  });

  it("says that a start gave no run after the wait", async () => {
    renderTask({ runs: [] });
    const button = await screen.findByRole("button", { name: "Run now" });
    vi.useFakeTimers({ shouldAdvanceTime: true });
    fireEvent.click(button);
    fireEvent.click(screen.getByRole("button", { name: "Start run" }));
    expect(await screen.findByText("Waiting for the run…")).toBeInTheDocument();
    act(() => { vi.advanceTimersByTime(START_WAIT_MS); });
    expect(await screen.findByText(/The start gave no run in 60 seconds/)).toBeInTheDocument();
  });

  // pages answers three runs in two pages. The first page holds the newest runs.
  const pages = (first: AgentTaskRun[]) => http.get(`${BASE}/runs`, ({ request }) => HttpResponse.json(
    new URL(request.url).searchParams.get("cursor")
      ? { items: [createAgentTaskRun({ id: "run-old" })], nextCursor: "" }
      : { items: first, nextCursor: "next" }));
  const runLinks = () => screen.getAllByRole("row").slice(1)
    .map((r) => new URLSearchParams(within(r).getByRole("link").getAttribute("href")?.split("?")[1]).get("run"));

  it("shows a run that a trigger starts while no run is live, and keeps the loaded pages", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    renderTask({ handlers: [pages([createAgentTaskRun({ id: "run-1" })])] });
    fireEvent.click(await screen.findByRole("button", { name: "Load more" }));
    await waitFor(() => expect(runLinks()).toEqual(["run-1", "run-old"]));
    server.use(pages([createAgentTaskRun({ id: "run-2", trigger: "cron", state: "running", endedAt: null }), createAgentTaskRun({ id: "run-1" })]));
    act(() => { vi.advanceTimersByTime(30_000); });
    await waitFor(() => expect(runLinks()).toEqual(["run-2", "run-1", "run-old"]));
  });

  it("repeats a failed run list read only at the slow interval", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    renderTask({ handlers: [http.get(`${BASE}/runs`, () => HttpResponse.json({ error: "x" }, { status: 500 }))] });
    const reads = () => calls.filter((c) => c.startsWith(`GET ${BASE}/runs`)).length;
    expect(await screen.findByText("The runs could not be read.")).toBeInTheDocument();
    expect(reads()).toBe(1);
    act(() => { vi.advanceTimersByTime(25_000); });
    await act(async () => { await vi.advanceTimersByTimeAsync(100); });
    expect(reads()).toBe(1);
    act(() => { vi.advanceTimersByTime(5_000); });
    await waitFor(() => expect(reads()).toBe(2));
  });

  it("says that the next runs could not be read, and lets the reader try again", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const first = [createAgentTaskRun({ id: "run-1", state: "running", endedAt: null })];
    renderTask({ handlers: [pages(first)] });
    const button = await screen.findByRole("button", { name: "Load more" });
    server.use(http.get(`${BASE}/runs`, ({ request }) => new URL(request.url).searchParams.get("cursor")
      ? HttpResponse.json({ error: "x" }, { status: 500 })
      : HttpResponse.json({ items: [...first, createAgentTaskRun({ id: "run-0" })], nextCursor: "next" })));
    fireEvent.click(button);
    expect((await screen.findByRole("alert")).textContent).toBe("The next runs could not be read.");
    expect(runLinks()).toEqual(["run-1"]);
    // An interval read of the first page does not remove the sentence.
    act(() => { vi.advanceTimersByTime(5_000); });
    await waitFor(() => expect(runLinks()).toEqual(["run-1", "run-0"]));
    expect(screen.getByRole("alert")).toBeInTheDocument();
    server.use(pages(first));
    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    await waitFor(() => expect(runLinks()).toContain("run-old"));
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("cancels a run after a confirmation, in the namespace of the task", async () => {
    const confirm = vi.spyOn(window, "confirm").mockReturnValueOnce(false).mockReturnValue(true);
    renderTask({ runs: [createAgentTaskRun({ state: "running", endedAt: null })] });
    const button = await screen.findByRole("button", { name: "Cancel" });
    const posts = () => calls.filter((c) => c.startsWith("POST"));
    fireEvent.click(button);
    expect(posts()).toEqual([]);
    fireEvent.click(button);
    await waitFor(() => expect(posts()).toEqual([`POST ${BASE}/runs/${TASK_RUN_ID}/cancel?namespace=agents-a`]));
    expect(confirm).toHaveBeenCalledTimes(2);
  });

  it("leads from a waiting run to its approval", async () => {
    renderTask({
      task: { status: { lastRun: { id: TASK_RUN_ID, trigger: "manual", state: "waiting_approval", at: "2026-12-20T10:00:00Z" } } },
      runs: [createAgentTaskRun({ state: "waiting_approval", endedAt: null })],
      approvals: [createTaskApproval()],
    });
    fireEvent.click(await screen.findByRole("link", { name: "Review" }));
    expect(await screen.findByRole("button", { name: "Approve" })).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Approvals" })).toHaveAttribute("aria-selected", "true");
  });

  it("shows the spec, the principal, and the conditions as text, with no edit control", async () => {
    const base = createAgentTask().spec;
    const { container } = renderTask({
      query: "&tab=settings",
      task: {
        spec: {
          ...base,
          goal: MARKUP,
          env: [{ name: "MODE", value: "fast" }],
          workspace: { repository: "https://git.example/acme/api.git", ref: "main" },
          reach: [{
            host: "api.example", port: 8443, env: "API_TOKEN", allowForks: true,
            credential: { secretRef: { name: "api", key: "token" }, header: "Authorization", prefix: "Bearer " },
          }, { host: "models.example", credential: { engineCredential: "model-key", header: "X-Api-Key" } }],
          limits: { timeout: "30m0s", concurrency: 1, concurrencyPolicy: "Skip" },
        },
        status: {
          conditions: [{ type: "SandboxReady", status: "False", reason: "NoCapacity", message: MARKUP, lastTransitionTime: "2026-12-01T00:00:00Z" }],
        },
      },
    });
    expect(await screen.findByText("agent:tenants/tenant-a/tasks/dependency-update")).toBeInTheDocument();
    // The goal and the message of the condition.
    expect(screen.getAllByText(MARKUP)).toHaveLength(2);
    expect(screen.getByText("SandboxReady").closest("li")?.textContent).toContain("False · NoCapacity");
    expect(screen.getByText("MODE=fast")).toBeInTheDocument();
    expect(screen.getByText("https://git.example/acme/api.git at main")).toBeInTheDocument();
    expect(screen.getByText(
      'https://api.example:8443 · credential api/token in Authorization with the prefix "Bearer" · variable API_TOKEN · also for forks',
    )).toBeInTheDocument();
    expect(screen.getByText("https://models.example · credential model-key of the secrets engine in X-Api-Key")).toBeInTheDocument();
    expect(screen.getByText("Pull request into the default branch")).toBeInTheDocument();
    expect(screen.getByText("Runs at one time: 1 (Skip)")).toBeInTheDocument();
    expect(container.querySelector("img, input, textarea, select")).toBeNull();
  });
});

describe("the page of one run", () => {
  const query = `&run=${TASK_RUN_ID}`;

  it("shows the transcript in order as inert text, with the state of the run", async () => {
    const { container } = renderTask({ query, runs: [createAgentTaskRun({ state: "failed", errorCode: "exit_nonzero", exitCode: 2 })] });
    expect(await screen.findByText("Failed · The command failed.")).toBeInTheDocument();
    await waitFor(() => expect(MockEventSource.instances.length).toBeGreaterThan(0));
    const es = MockEventSource.instances[MockEventSource.instances.length - 1];
    act(() => {
      es.emitNamedEvent("task_status", JSON.stringify({ phase: "started" }), "1");
      es.emitNamedEvent("output", JSON.stringify({ chunk: 1, stream: "stdout", text: `first ${MARKUP}\n` }), "2");
      es.emitNamedEvent("output", JSON.stringify({ chunk: 2, stream: "stdout", text: "second\n" }), "3");
      es.emitNamedEvent("error", JSON.stringify({ code: "exit_nonzero", message: `exit code 2 ${MARKUP}` }), "4");
    });
    expect(await screen.findByText("The sandbox started.")).toBeInTheDocument();
    expect(container.textContent).toContain(`first ${MARKUP}\nsecond\n`);
    expect(screen.getByRole("alert").textContent).toContain(`exit code 2 ${MARKUP}`);
    expect(container.querySelector("img")).toBeNull();
    expect(container.querySelector('a[href*="evil.example"]')).toBeNull();
  });

  it("shows that the run waits for a worker until its sandbox starts", async () => {
    // The row of the run list still holds the wait after the start, because no new state reads it again.
    renderTask({ query, runs: [createAgentTaskRun({ state: "running", waitReason: "no_worker", exitCode: null, endedAt: null })] });
    const state = (await screen.findByText("State")).nextElementSibling;
    await waitFor(() => expect(MockEventSource.instances.length).toBeGreaterThan(0));
    const es = MockEventSource.instances[MockEventSource.instances.length - 1];
    act(() => es.emitNamedEvent("task_status", JSON.stringify({ phase: "waiting", message: "no worker is free, so the run waits" }), "1"));
    expect(await screen.findByText("Status: no worker is free, so the run waits")).toBeInTheDocument();
    expect(state?.textContent).toBe("Waiting for a free worker");
    act(() => es.emitNamedEvent("task_status", JSON.stringify({ phase: "started" }), "2"));
    expect(await screen.findByText("The sandbox started.")).toBeInTheDocument();
    expect(state?.textContent).toBe("Running");
  });

  it("shows the exit code, the usage as the image reported it, the approval, and the pull request", async () => {
    const { container } = renderTask({
      query,
      runs: [createAgentTaskRun({ usage: { tokens: 12.5, note: MARKUP }, pullRequestUrl: "https://git.example/acme/api/pulls/7" })],
      approvals: [createTaskApproval({ state: "approved", resolvedBy: "alice" })],
    });
    const link = await screen.findByRole("link", { name: "https://git.example/acme/api/pulls/7" });
    expect(link).toHaveAttribute("rel", "noopener noreferrer");
    const usage = screen.getByText("Usage, as reported by the image").nextElementSibling;
    expect(usage?.textContent).toContain("12.5");
    expect(usage?.textContent).toContain(MARKUP);
    expect(screen.getByText("Approved by alice")).toBeInTheDocument();
    expect(screen.getByText("Exit code").nextElementSibling?.textContent).toBe("0");
    expect(container.querySelector("img")).toBeNull();
  });

  it("names the build that denied the approval", async () => {
    renderTask({
      query,
      runs: [createAgentTaskRun({ state: "cancelled", endedAt: "2026-12-20T10:05:00Z" })],
      approvals: [createTaskApproval({ state: "denied", resolvedBy: { tenant: "payments", job: "payments/deploy", runId: "r1", buildNumber: 41 } })],
    });
    expect(await screen.findByText("Denied by the build payments/deploy #41")).toBeInTheDocument();
  });

  it("shows the approval of a follow-up of a run that a refused push ended", async () => {
    renderTask({
      query,
      runs: [createAgentTaskRun({ state: "failed", errorCode: "branch_moved", endedAt: "2026-12-20T10:05:00Z" })],
      approvals: [createTaskApproval({ tool: "update_pull_request", state: "approved", resolvedBy: "alice" })],
    });
    expect(await screen.findByText("Failed · Another person pushed to the branch of the pull request.")).toBeInTheDocument();
    expect(screen.getByText("Approved by alice")).toBeInTheDocument();
  });

  it.each(["javascript:alert(1)", "data:text/html,x", "//evil.example/x"])("shows %s as text and not as a link", async (url) => {
    renderTask({ query, runs: [createAgentTaskRun({ pullRequestUrl: url })] });
    const value = await screen.findByText(url);
    expect(value.closest("a")).toBeNull();
  });

  it("shows the inputs of the run as text, with their lines", async () => {
    const { container } = renderTask({
      query,
      runs: [createAgentTaskRun()],
      handlers: [http.get("/api/v1/assistant/sessions/:id", () => HttpResponse.json({
        session: createTaskSession({ context: { inputs: { prompt: `Fix it.\n${MARKUP}`, body: { number: 7 } } } }), approvals: [],
      }))],
    });
    const inputs = await screen.findByRole("region", { name: "Inputs" });
    expect(within(inputs).getByText("prompt").nextElementSibling?.textContent).toBe(`Fix it.\n${MARKUP}`);
    expect(within(inputs).getByText("body").nextElementSibling?.textContent).toBe('{\n  "number": 7\n}');
    expect(container.querySelector("img")).toBeNull();
  });

  it("shows no inputs card for a run with no inputs", async () => {
    renderTask({ query, runs: [createAgentTaskRun()] });
    expect(await screen.findByText("Exit code")).toBeInTheDocument();
    expect(screen.queryByRole("region", { name: "Inputs" })).toBeNull();
  });

  it("refuses the id of a session of another task", async () => {
    renderTask({
      query,
      runs: [createAgentTaskRun()],
      handlers: [http.get("/api/v1/assistant/sessions/:id", () => HttpResponse.json({
        session: createTaskSession({ principal: "agent:tenants/tenant-a/tasks/other" }), approvals: [],
      }))],
    });
    expect(await screen.findByText("This run is not available.")).toBeInTheDocument();
    expect(MockEventSource.instances).toHaveLength(0);
  });

  it("finds an older run on a later page", async () => {
    renderTask({
      query,
      runs: [createAgentTaskRun()],
      handlers: [http.get(`${BASE}/runs`, ({ request }) => {
        const cursor = new URL(request.url).searchParams.get("cursor");
        return HttpResponse.json(cursor
          ? { items: [createAgentTaskRun({ exitCode: 3 })], nextCursor: "" }
          : { items: [createAgentTaskRun({ id: "newer" })], nextCursor: "next" });
      })],
    });
    expect((await screen.findByText("Exit code")).nextElementSibling?.textContent).toBe("3");
  });

  it("says that the run is older than the pages that it reads", async () => {
    renderTask({
      query,
      runs: [createAgentTaskRun()],
      handlers: [http.get(`${BASE}/runs`, () => HttpResponse.json({ items: [], nextCursor: "more" }))],
    });
    expect(await screen.findByText(/This run is older than the runs that the page reads/)).toBeInTheDocument();
    // Only the list walk counts. The read of one run is a separate route.
    expect(calls.filter((c) => c.startsWith(`GET ${BASE}/runs?`))).toHaveLength(5);
  });

  it("shows the card of the pull request of a run that the run list does not reach", async () => {
    renderTask({
      query,
      runs: [createAgentTaskRun({ pullRequestNumber: 58 })],
      handlers: [
        http.get(`${BASE}/runs`, () => HttpResponse.json({ items: [], nextCursor: "more" })),
        http.get(`${BASE}/runs/${TASK_RUN_ID}`, () => HttpResponse.json({
          ...createAgentTaskRun({ pullRequestNumber: 58 }),
          pullRequest: createPullRequestState(),
        })),
      ],
    });
    expect(await screen.findByRole("link", { name: "#58" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Ask for changes" })).toBeEnabled();
  });

  it("says that the facts of the run list could not be read", async () => {
    renderTask({
      query,
      runs: [createAgentTaskRun()],
      handlers: [http.get(`${BASE}/runs`, () => HttpResponse.json({ error: "x" }, { status: 500 }))],
    });
    expect((await screen.findByRole("alert")).textContent).toBe("The exit code, the usage, and the pull request could not be read.");
    expect(screen.getByText("Trigger")).toBeInTheDocument();
    expect(screen.queryByText("Exit code")).toBeNull();
  });

  it("shows no pull request card for a run without a pull request", async () => {
    renderTask({ query, runs: [createAgentTaskRun({ id: TASK_RUN_ID })] });
    expect(await screen.findByText("Transcript")).toBeInTheDocument();
    expect(screen.queryByText(/Pull request #/)).toBeNull();
    expect(screen.queryByRole("button", { name: "Ask for changes" })).toBeNull();
  });

  it("shows the card of the pull request and polls it until the active run ends, then the buttons are active", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const runs = [createAgentTaskRun({ id: TASK_RUN_ID, pullRequestNumber: 58, state: "completed" })];
    const pullRequests = [createPullRequestState({ activeRun: "0192f0a1-7c2e-7000-8000-000000000001" })];
    renderTask({ query, runs, pullRequests });
    expect(await screen.findByText("The run 0192f0a1 works on this pull request.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Ask for changes" })).toBeDisabled();
    // The run that works on the pull request ends, and a newer run is in the rows.
    pullRequests[0] = createPullRequestState();
    runs.unshift(createAgentTaskRun({ id: "run-2", pullRequestNumber: 58, followUp: { cause: "request" }, startedAt: "2026-12-21T10:00:00Z" }));
    act(() => { vi.advanceTimersByTime(RUN_REFRESH_MS); });
    expect(await screen.findByText("A person asked for changes")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Ask for changes" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "Update from main" })).toBeEnabled();
  });

  it("shows a run of a request that the card starts, with no reload of the page", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const runs = [createAgentTaskRun({ id: TASK_RUN_ID, pullRequestNumber: 58, state: "completed" })];
    renderTask({ query, runs, pullRequests: [createPullRequestState()] });
    fireEvent.click(await screen.findByRole("button", { name: "Ask for changes" }));
    server.use(http.post(`${BASE}/run`, () => {
      runs.unshift(createAgentTaskRun({ id: "run-3", requestId: "request-1", pullRequestNumber: 58, followUp: { cause: "request" }, startedAt: "2026-12-22T10:00:00Z" }));
      return HttpResponse.json({ requestId: "request-1" }, { status: 202 });
    }));
    fireEvent.click(screen.getByRole("button", { name: "Ask" }));
    expect(await screen.findByText("A person asked for changes")).toBeInTheDocument();
    expect(calls.filter((c) => c.startsWith("GET /api/v1/pipelines/tenant-a/tasks/dependency-update/runs/" + TASK_RUN_ID))).not.toHaveLength(0);
  });

  it("cancels a run that waits for approval", async () => {
    vi.spyOn(window, "confirm").mockReturnValue(true);
    renderTask({ query, runs: [createAgentTaskRun({ state: "waiting_approval", endedAt: null })] });
    expect(await screen.findByText("The run waits for approval.")).toBeInTheDocument();
    server.use(http.post(`${BASE}/runs/:run/cancel`, () => HttpResponse.json({ error: "a push is in progress" }, { status: 409 })));
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect((await screen.findByText("a push is in progress"))).toBeInTheDocument();
    expect(calls).toContain(`POST ${BASE}/runs/${TASK_RUN_ID}/cancel?namespace=agents-a`);
  });
});

describe("the pipeline trigger of a task", () => {
  it.each([
    ["a list", ["app/main", "deploy/*"], "Pipeline: app/main, deploy/*"],
    ["an empty list", [], "Pipeline: any job"],
    ["no list", undefined, "Pipeline: any job"],
  ])("shows the jobs of a pipeline trigger with %s", async (_name, jobs, text) => {
    const base = createAgentTask().spec;
    renderTask({ query: "&tab=settings", task: { spec: { ...base, triggers: [{ type: "pipeline", jobs }] } } });
    expect(await screen.findByText(text)).toBeInTheDocument();
  });
});

describe("the automatic follow-ups of a task", () => {
  it("shows the block on the Settings tab with its three causes", async () => {
    const base = createAgentTask().spec;
    renderTask({
      query: "&tab=settings",
      task: {
        spec: { ...base, outputs: { notes: true, pullRequest: { followUps: { causes: ["build_failed", "changes_requested", "conflict"] } } } },
      },
    });
    expect(
      await screen.findByText("Automatic follow-ups: A build failed, A review requested changes, Conflict with the target branch"),
    ).toBeInTheDocument();
  });

  it("names the cause pipeline on the Settings tab", async () => {
    const base = createAgentTask().spec;
    renderTask({
      query: "&tab=settings",
      task: { spec: { ...base, outputs: { pullRequest: { followUps: { causes: ["pipeline"] } } } } },
    });
    expect(await screen.findByText("Automatic follow-ups: A pipeline build asked for changes")).toBeInTheDocument();
  });

  it("names a run that no person asked for as an automatic follow-up", async () => {
    renderTask({ runs: [createAgentTaskRun({ trigger: "follow_up" })] });
    expect(await screen.findByText("Automatic follow-up")).toBeInTheDocument();
  });
});

describe("started by", () => {
  const BUILD = { tenant: "payments", job: "payments/deploy", runId: "run-53", buildNumber: 53, url: "https://varroa.example/x" };
  const show = async (session: Partial<AssistantSession>) => {
    renderTask({
      runs: [createAgentTaskRun()],
      query: `&run=${TASK_RUN_ID}`,
      handlers: [http.get(`/api/v1/assistant/sessions/${TASK_RUN_ID}`, () =>
        HttpResponse.json({ session: createTaskSession(session), approvals: [] }))],
    });
    await screen.findByText("State");
  };
  const line = (name: string) => screen.queryByText(name, { selector: "dt" })?.nextElementSibling as HTMLElement | null | undefined;
  const expectTenantAlone = (name: string) => {
    expect(line(name)).toHaveTextContent(/^A build of payments$/);
    expect(within(line(name)!).queryByRole("link")).toBeNull();
    expect(document.body.textContent).not.toMatch(/undefined|payments\/deploy|#53|run-53/);
  };

  it("A reader of the build gets the link", async () => {
    await show({ startedBy: BUILD });
    const link = within(line("Started by")!).getByRole("link", { name: "payments/deploy #53" });
    expect(link).toHaveAttribute("href", "/pipelines/payments/payments%2Fdeploy/run-53");
    expect(line("Cancelled by")).toBeUndefined();
  });

  it("A reader who cannot read the build", async () => {
    await show({ startedBy: { tenant: "payments" } });
    expectTenantAlone("Started by");
  });

  it("a build with one field absent counts as the tenant alone", async () => {
    await show({ startedBy: { ...BUILD, buildNumber: undefined } });
    expectTenantAlone("Started by");
  });

  it("A build cancelled the task run", async () => {
    await show({ state: "cancelled", startedBy: BUILD, cancelledBy: BUILD });
    expect(within(line("Cancelled by")!).getByRole("link", { name: "payments/deploy #53" })).toBeInTheDocument();
  });

  it("A build that the reader cannot read cancelled the task run", async () => {
    await show({ state: "cancelled", startedBy: { tenant: "payments" }, cancelledBy: "run:payments" });
    expectTenantAlone("Started by");
    expectTenantAlone("Cancelled by");
  });

  it("A person started the task run", async () => {
    await show({ state: "cancelled", cancelledBy: "alice@example.com" });
    expect(line("Started by")).toBeUndefined();
    expect(line("Cancelled by")).toHaveTextContent("alice@example.com");
  });
});
