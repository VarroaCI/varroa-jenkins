import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { useQuery } from "@tanstack/react-query";
import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import { renderWithProviders } from "../../test/render-utils";
import { createAgentTask, createAgentTaskRun, createPullRequestState, TASK_RUN_ID } from "../../test/agentTaskFactories";
import type { AgentTask, AgentTaskPullRequestState, AgentTaskRun } from "../../types/agentTask";
import type { Permissions } from "../../types/auth";
import { START_WAIT_MS } from "./agentTaskRuns";
import { PullRequestRunsCard } from "./PullRequestRunsCard";

const server = setupServer();
beforeAll(() => server.listen());
afterEach(() => {
  server.resetHandlers();
  vi.restoreAllMocks();
});
afterAll(() => server.close());

const RUN_PATH = "/api/v1/pipelines/tenant-a/tasks/dependency-update/run";
const WRITER = { global: {}, scopes: [], tenants: [{ tenant: "tenant-a", jobs: [], capabilities: { pipelines: { read: true, write: true } } }] } as unknown as Permissions;
const READER = { global: {}, scopes: [], tenants: [{ tenant: "tenant-a", jobs: [], capabilities: { pipelines: { read: true } } }] } as unknown as Permissions;

interface HarnessProps {
  rows?: AgentTaskRun[];
  nextCursor?: string;
  fail?: boolean;
  state?: AgentTaskPullRequestState;
  runId?: string;
  task?: AgentTask;
}

/** Harness reads the rows with a real query, so the card gets the same result type as the page. */
function Harness({ rows = [], nextCursor = "", fail = false, state = createPullRequestState(), runId = TASK_RUN_ID, task = createAgentTask() }: HarnessProps) {
  const runs = useQuery({
    queryKey: ["pull-request-rows", JSON.stringify(rows), nextCursor, fail],
    queryFn: async () => {
      if (fail) throw new Error("read failed");
      return { items: rows, nextCursor };
    },
  });
  return (
    <PullRequestRunsCard
      task={task}
      runId={runId}
      state={state}
      runs={runs}
      onStarted={() => {}}
    />
  );
}

function renderCard(props: HarnessProps = {}, permissions: Permissions = WRITER) {
  return renderWithProviders(<Harness {...props} />, { permissions });
}

describe("PullRequestRunsCard", () => {
  it("shows the rows, the causes, and the links, and the first run has no cause of a follow-up", async () => {
    renderCard({
      runId: "run-second",
      rows: [
        createAgentTaskRun({ id: "run-second", startedAt: "2026-12-21T10:00:00Z", followUp: { cause: "request" } }),
        createAgentTaskRun({ id: "run-first", startedAt: "2026-12-20T10:00:00Z" }),
      ],
    });
    const list = await screen.findByRole("list", { name: "Runs of the pull request" });
    const rows = within(list).getAllByRole("listitem");
    expect(rows).toHaveLength(2);
    expect(rows[0].textContent).toContain("A person asked for changes");
    expect(rows[1].textContent).toContain("Opened the pull request");
    expect(within(rows[0]).getByRole("link")).toHaveAttribute(
      "href", "/pipelines/tenant-a/tasks/dependency-update?namespace=agents-a&run=run-second");
    expect(within(rows[0]).getByRole("link")).toHaveAttribute("aria-current", "true");
    expect(within(rows[1]).getByRole("link")).not.toHaveAttribute("aria-current");
  });

  it("names the cause changes_requested as a review that requested changes", async () => {
    renderCard({ rows: [createAgentTaskRun({ id: "run-review", followUp: { cause: "changes_requested" } })] });
    expect(await screen.findByText("A review requested changes")).toBeInTheDocument();
  });

  it("names an unknown cause as it is", async () => {
    renderCard({ rows: [createAgentTaskRun({ id: "run-x", followUp: { cause: "rebase" } })] });
    expect(await screen.findByText("rebase")).toBeInTheDocument();
  });

  it("shows the number as a link to the forge, and an address with the javascript scheme is no link", async () => {
    const { unmount } = renderCard({ rows: [createAgentTaskRun()] });
    expect(await screen.findByRole("link", { name: "#58" })).toHaveAttribute("href", "https://git.example/acme/api/pulls/58");
    unmount();
    renderCard({ rows: [createAgentTaskRun()], state: createPullRequestState({ url: "javascript:alert(1)" }) });
    expect(await screen.findByText("Pull request #58")).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "#58" })).toBeNull();
  });

  it("says that the card shows the newest 50 runs when a next page exists", async () => {
    const rows = Array.from({ length: 50 }, (_, i) => createAgentTaskRun({ id: `run-${i}` }));
    renderCard({ rows, nextCursor: "more" });
    expect(await screen.findByText("The card shows the newest 50 runs.")).toBeInTheDocument();
  });

  it("shows no bound text when the rows fit in one page", async () => {
    renderCard({ rows: [createAgentTaskRun()] });
    expect(await screen.findByRole("list", { name: "Runs of the pull request" })).toBeInTheDocument();
    expect(screen.queryByText(/The card shows the newest/)).toBeNull();
  });

  it("shows an alert when the rows cannot be read, and keeps the title", async () => {
    renderCard({ fail: true });
    expect(await screen.findByRole("alert")).toHaveTextContent("The runs of the pull request could not be read.");
    expect(screen.getByText("#58")).toBeInTheDocument();
  });

  it("shows the branch and the base in text nodes", async () => {
    const { container } = renderCard({ rows: [createAgentTaskRun()] });
    await screen.findByRole("list", { name: "Runs of the pull request" });
    const bdi = Array.from(container.querySelectorAll("bdi")).map((el) => el.textContent);
    expect(bdi).toEqual(["varroa/dependency-update/4d2a6c8e0f17", "main"]);
  });

  it("shows no button to a reader, only the rows", async () => {
    renderCard({ rows: [createAgentTaskRun()] }, READER);
    await screen.findByRole("list", { name: "Runs of the pull request" });
    expect(screen.queryByRole("button", { name: "Ask for changes" })).toBeNull();
    expect(screen.queryByRole("button", { name: /^Update from/ })).toBeNull();
  });

  const base = createAgentTask().spec;
  it.each([
    ["not accepted", createAgentTask({ acceptance: { accepted: false, reason: "NamespaceNotOwned", message: "The namespace is not owned." } }), createPullRequestState(), "The task is not accepted."],
    ["disabled", createAgentTask({ spec: { ...base, enabled: false } }), createPullRequestState(), "The task is disabled."],
    ["no pull request output", createAgentTask({ spec: { ...base, outputs: { notes: true } } }), createPullRequestState(), "The task opens no pull request."],
    ["a run works", createAgentTask(), createPullRequestState({ activeRun: "0192f0a1-7c2e-7000-8000-000000000001" }), "The run 0192f0a1 works on this pull request."],
  ])("disables both buttons and names the reason when the task is %s", async (_name, task, state, reason) => {
    renderCard({ rows: [createAgentTaskRun()], task, state });
    expect(await screen.findByText(reason)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Ask for changes" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Update from main" })).toBeDisabled();
  });

  it("sends the request of a person as inputs.prompt with the number of the pull request", async () => {
    const bodies: string[] = [];
    server.use(http.post(RUN_PATH, async ({ request }) => {
      bodies.push(await request.text());
      return HttpResponse.json({ requestId: "request-7" }, { status: 202 });
    }));
    renderCard({ rows: [createAgentTaskRun()] });
    fireEvent.click(await screen.findByRole("button", { name: "Ask for changes" }));
    expect(screen.getByRole("dialog", { name: "Ask for changes of pull request #58" })).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText("Request"), { target: { value: "Rebase on main" } });
    fireEvent.click(screen.getByRole("button", { name: "Ask" }));
    expect(await screen.findByText("The request is stored. The run appears here in some seconds.")).toBeInTheDocument();
    expect(JSON.parse(bodies[0])).toEqual({ inputs: { prompt: "Rebase on main" }, pullRequest: 58 });
  });

  it("sends the update after the confirmation, and names the branch and the base", async () => {
    const bodies: string[] = [];
    server.use(http.post(RUN_PATH, async ({ request }) => {
      bodies.push(await request.text());
      return HttpResponse.json({ requestId: "request-8" }, { status: 202 });
    }));
    const confirm = vi.spyOn(window, "confirm").mockReturnValue(true);
    renderCard({ rows: [createAgentTaskRun()] });
    fireEvent.click(await screen.findByRole("button", { name: "Update from main" }));
    expect(confirm).toHaveBeenCalledWith("Merge main into varroa/dependency-update/4d2a6c8e0f17? A clean merge needs no approval.");
    expect(await screen.findByText("The request is stored. The run appears here in some seconds.")).toBeInTheDocument();
    expect(bodies.map((b) => JSON.parse(b))).toEqual([{ pullRequest: 58, update: true }]);
  });

  it("sends nothing after a refused confirmation", async () => {
    const bodies: string[] = [];
    server.use(http.post(RUN_PATH, async ({ request }) => {
      bodies.push(await request.text());
      return HttpResponse.json({ requestId: "request-9" }, { status: 202 });
    }));
    vi.spyOn(window, "confirm").mockReturnValue(false);
    renderCard({ rows: [createAgentTaskRun()] });
    fireEvent.click(await screen.findByRole("button", { name: "Update from main" }));
    expect(bodies).toEqual([]);
    expect(screen.queryByText("The request is stored. The run appears here in some seconds.")).toBeNull();
  });

  it("shows the text of the server for a 409 of the update", async () => {
    server.use(http.post(RUN_PATH, () => HttpResponse.json({ error: "a run works on this pull request" }, { status: 409 })));
    vi.spyOn(window, "confirm").mockReturnValue(true);
    renderCard({ rows: [createAgentTaskRun()] });
    fireEvent.click(await screen.findByRole("button", { name: "Update from main" }));
    expect((await screen.findByRole("alert")).textContent).toBe("a run works on this pull request");
  });

  it("shows the text of the server for a 409 of the request, and keeps the typed text", async () => {
    server.use(http.post(RUN_PATH, () => HttpResponse.json({ error: "the agent task is at its limit of 1 running runs" }, { status: 409 })));
    renderCard({ rows: [createAgentTaskRun()] });
    fireEvent.click(await screen.findByRole("button", { name: "Ask for changes" }));
    fireEvent.change(screen.getByLabelText("Request"), { target: { value: "Keep this text" } });
    fireEvent.click(screen.getByRole("button", { name: "Ask" }));
    expect((await screen.findByRole("alert")).textContent).toBe("the agent task is at its limit of 1 running runs");
    await waitFor(() => expect(screen.getByLabelText("Request")).toHaveValue("Keep this text"));
  });

  it("marks the present run with the text This run after its cause, and no other row", async () => {
    renderCard({
      runId: "run-second",
      rows: [
        createAgentTaskRun({ id: "run-second", startedAt: "2026-12-21T10:00:00Z", followUp: { cause: "request" } }),
        createAgentTaskRun({ id: "run-first", startedAt: "2026-12-20T10:00:00Z" }),
      ],
    });
    const list = await screen.findByRole("list", { name: "Runs of the pull request" });
    const rows = within(list).getAllByRole("listitem");
    expect(rows[0].textContent).toContain("A person asked for changes This run");
    expect(rows[1].textContent).not.toContain("This run");
  });

  it("disables both buttons while a live row has no active run, and names the run of that row", async () => {
    renderCard({
      rows: [createAgentTaskRun({ id: "0192f0a1-7c2e-7000-8000-000000000001", state: "running", endedAt: null })],
      state: createPullRequestState(),
    });
    expect(await screen.findByText("The run 0192f0a1 works on this pull request.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Ask for changes" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Update from main" })).toBeDisabled();
  });

  it("shows the stored text until the row of the start arrives, then the text goes away", async () => {
    server.use(http.post(RUN_PATH, () => HttpResponse.json({ requestId: "request-8" }, { status: 202 })));
    vi.spyOn(window, "confirm").mockReturnValue(true);
    const { rerender } = renderCard({ rows: [createAgentTaskRun()] });
    fireEvent.click(await screen.findByRole("button", { name: "Update from main" }));
    expect(await screen.findByText("The request is stored. The run appears here in some seconds.")).toBeInTheDocument();
    rerender(<Harness rows={[createAgentTaskRun(), createAgentTaskRun({ id: "run-new", requestId: "request-8", followUp: { cause: "update" } })]} />);
    await waitFor(() => expect(screen.queryByText("The request is stored. The run appears here in some seconds.")).toBeNull());
    expect(screen.queryByText(/The start gave no run/)).toBeNull();
  });

  it("shows the no-run text after 60 seconds when no row holds the start", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      server.use(http.post(RUN_PATH, () => HttpResponse.json({ requestId: "request-9" }, { status: 202 })));
      vi.spyOn(window, "confirm").mockReturnValue(true);
      renderCard({ rows: [createAgentTaskRun()] });
      fireEvent.click(await screen.findByRole("button", { name: "Update from main" }));
      expect(await screen.findByText("The request is stored. The run appears here in some seconds.")).toBeInTheDocument();
      act(() => { vi.advanceTimersByTime(START_WAIT_MS); });
      expect(await screen.findByText("The start gave no run in 60 seconds. The task can have changed. Read the settings and start it again.")).toBeInTheDocument();
      expect(screen.queryByText("The request is stored. The run appears here in some seconds.")).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("PullRequestRunsCard automatic rounds", () => {
  const base = createAgentTask().spec;
  const withBlock = createAgentTask({
    spec: { ...base, outputs: { notes: true, pullRequest: { followUps: { causes: ["build_failed"] } } } },
  });
  const noBlock = createAgentTask({ spec: { ...base, outputs: { notes: true, pullRequest: {} } } });

  it("shows the count 2 of 3 for a task with the block", async () => {
    renderCard({ rows: [createAgentTaskRun()], task: withBlock, state: createPullRequestState({ rounds: 2 }) });
    expect(await screen.findByText("2 of 3")).toBeInTheDocument();
  });

  it("shows no count for a task with no block and no round", async () => {
    renderCard({ rows: [createAgentTaskRun()], task: noBlock, state: createPullRequestState({ rounds: 0 }) });
    await screen.findByRole("list", { name: "Runs of the pull request" });
    expect(screen.queryByText(/automatic rounds/)).toBeNull();
  });

  it("keeps the count for a task that lost its block after a round", async () => {
    renderCard({ rows: [createAgentTaskRun()], task: noBlock, state: createPullRequestState({ rounds: 1 }) });
    expect(await screen.findByText("1 of 3")).toBeInTheDocument();
  });

  it("shows the state Waits for a person behind sixty newer skipped rows", async () => {
    const rows = Array.from({ length: 60 }, (_, i) =>
      createAgentTaskRun({ id: `run-skip-${i}`, state: "skipped", skipReason: "not_permitted", startedAt: `2026-12-22T10:${String(i).padStart(2, "0")}:00Z` }));
    renderCard({ rows, task: withBlock, state: createPullRequestState({ rounds: 3, waitsForPerson: true }) });
    expect(await screen.findByText("Waits for a person")).toBeInTheDocument();
    expect(screen.getByText("3 of 3")).toBeInTheDocument();
  });
});
