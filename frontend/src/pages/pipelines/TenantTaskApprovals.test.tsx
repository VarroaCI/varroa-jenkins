import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { http, HttpResponse, type HttpHandler } from "msw";
import { setupServer } from "msw/node";
import { renderWithProviders } from "../../test/render-utils";
import { createHandlers } from "../../test/handlers";
import { createAgentTask, createAgentTaskRun, createTaskApproval } from "../../test/agentTaskFactories";
import type { AssistantApproval } from "../../types/assistant";
import type { Permissions } from "../../types/auth";
import { TenantTaskApprovals } from "./TenantTaskApprovals";

const mockPaused = vi.fn();
vi.mock("../../components/assistant/AssistantProvider", async (orig) => ({
  ...(await orig<typeof import("../../components/assistant/AssistantProvider")>()),
  useAssistant: () => ({ paused: mockPaused() }),
}));

const server = setupServer();
let writes: { path: string; body: string }[] = [];
let approvalReads: string[] = [];
beforeAll(() => {
  server.listen();
  server.events.on("request:start", async ({ request }) => {
    const url = new URL(request.url);
    if (request.method === "POST") writes.push({ path: url.pathname, body: await request.clone().text() });
    if (url.pathname === "/api/v1/assistant/approvals") approvalReads.push(url.search);
  });
});
beforeEach(() => {
  writes = [];
  approvalReads = [];
  mockPaused.mockReturnValue(false);
});
afterEach(() => server.resetHandlers());
afterAll(() => server.close());

const grant = (capabilities: object) =>
  ({ global: {}, scopes: [], tenants: [{ tenant: "tenant-a", jobs: [], capabilities }] }) as unknown as Permissions;
const WRITER = grant({ pipelines: { read: true, write: true } });
const READER = grant({ pipelines: { read: true } });
const approval = createTaskApproval();
const APPROVE = `/api/v1/assistant/approvals/${approval.id}/approve`;
const DENY = `/api/v1/assistant/approvals/${approval.id}/deny`;

function renderPanel(item: AssistantApproval = approval, permissions = WRITER, handlers: HttpHandler[] = []) {
  server.use(...createHandlers({
    agentTasks: {
      tasks: [createAgentTask()],
      runs: [createAgentTaskRun({ id: "done" }), createAgentTaskRun({ state: "waiting_approval", endedAt: null })],
      approvals: [item],
    },
    permissions: permissions as never,
  }));
  server.use(...handlers);
  return renderWithProviders(<TenantTaskApprovals task={createAgentTask()} />, { permissions });
}

const refuse = (path: string, status: number, body: object) =>
  server.use(http.post(path, () => HttpResponse.json(body, { status })));

describe("TenantTaskApprovals", () => {
  it("shows the change and lets a tenant writer decide", async () => {
    renderPanel();
    expect(await screen.findByRole("button", { name: "Approve" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "Deny" })).toBeEnabled();
    expect(screen.getByText("https://git.example/acme/api.git")).toBeInTheDocument();
    expect(screen.getByText("The default branch")).toBeInTheDocument();
    expect(screen.getByText("varroa/dependency-update/1")).toBeInTheDocument();
    expect(screen.getByText("2 files, +12 −3 lines")).toBeInTheDocument();
    expect(within(screen.getByRole("list", { name: "Commits" })).getByRole("listitem").textContent).toBe(`${"c".repeat(12)} Update left-pad`);
    expect(within(screen.getByRole("list", { name: "Changed files" })).getAllByRole("listitem").map((li) => li.textContent))
      .toEqual(["package.json", "package-lock.json"]);
    // Only the run that waits is read, and only its pending approvals.
    expect(approvalReads).toEqual([`?state=pending&session=${approval.sessionId}`]);
  });

  it("renders each value of the run as inert text", async () => {
    const markup = (name: string) => `${name} <img src=x onerror=alert(1)> [link](https://evil.example)`;
    const { container } = renderPanel(createTaskApproval({
      arguments: {
        repo: markup("repo"), base: markup("base"), branch: markup("branch"), title: markup("title"), body: markup("body"),
        commits: [{ sha: "ab", subject: markup("subject") }], files: [markup("file")], insertions: 1, deletions: 0,
      },
    }));
    for (const name of ["repo", "base", "branch", "title", "body", "subject", "file"]) {
      expect(await screen.findByText(markup(name))).toBeInTheDocument();
    }
    expect(container.querySelector("img")).toBeNull();
    expect(container.querySelector('a[href*="evil.example"]')).toBeNull();
  });

  it("hides the decision from a reader", async () => {
    renderPanel(approval, READER);
    expect(await screen.findByText("Update left-pad")).toBeInTheDocument();
    expect(screen.queryByRole("button")).toBeNull();
  });

  it("blocks Approve only while the assistant is paused", async () => {
    mockPaused.mockReturnValue(true);
    renderPanel();
    expect(await screen.findByRole("button", { name: "Approve" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Deny" })).toBeEnabled();
    expect(screen.getByText("The assistant is paused.")).toBeInTheDocument();
  });

  it("approves one time and reads the list again", async () => {
    renderPanel();
    const button = await screen.findByRole("button", { name: "Approve" });
    let answer = () => {};
    server.use(
      http.post(APPROVE, async () => {
        await new Promise<void>((resolve) => { answer = resolve; });
        server.use(http.get("/api/v1/assistant/approvals", () => HttpResponse.json({ items: [], nextCursor: "" })));
        return HttpResponse.json({ approval: { ...approval, state: "approved" }, result: { content: "", isError: false } });
      }),
    );
    fireEvent.click(button);
    expect(await screen.findByText(/Varroa pushes the branch/)).toBeInTheDocument();
    expect(button).toBeDisabled();
    fireEvent.click(button);
    await waitFor(() => expect(writes).toHaveLength(1));
    answer();
    expect((await screen.findByText(/The pull request is open/)).textContent).toContain("Open the run");
    expect(await screen.findByText("No approvals are waiting.")).toBeInTheDocument();
    expect(writes.map((w) => w.path)).toEqual([APPROVE]);
  });

  it("sends the reason of a denial", async () => {
    renderPanel();
    fireEvent.change(await screen.findByLabelText("Reason"), { target: { value: "wrong branch" } });
    server.use(http.post(DENY, () => HttpResponse.json({ approval: { ...approval, state: "denied" }, result: { content: "", isError: false } })));
    fireEvent.click(screen.getByRole("button", { name: "Deny" }));
    expect(await screen.findByText(/The approval is denied/)).toBeInTheDocument();
    expect(writes).toEqual([{ path: DENY, body: JSON.stringify({ reason: "wrong branch" }) }]);
  });

  it("keeps the row after a failed push and shows the message of the server as text", async () => {
    const { container } = renderPanel();
    refuse(APPROVE, 502, { error: "the pull request is not open: <img src=x> remote rejected", code: "push_refused" });
    fireEvent.click(await screen.findByRole("button", { name: "Approve" }));
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe("the pull request is not open: <img src=x> remote rejected");
    expect(alert.closest("li")).not.toBeNull();
    expect(container.querySelector("img")).toBeNull();
    await waitFor(() => expect(screen.getByRole("button", { name: "Approve" })).toBeEnabled());
    expect(approvalReads.length).toBeGreaterThan(1);
  });

  it.each(["bundle_gone", "repository_too_large", "fork_run"])("keeps the row and shows the message for the code %s", async (code) => {
    renderPanel();
    refuse(APPROVE, 502, { error: `the pull request is not open: cause of ${code}`, code });
    fireEvent.click(await screen.findByRole("button", { name: "Approve" }));
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe(`the pull request is not open: cause of ${code}`);
    expect(alert.closest("li")).not.toBeNull();
    await waitFor(() => expect(screen.getByRole("button", { name: "Approve" })).toBeEnabled());
  });

  it("shows an error result of an approval next to its row", async () => {
    renderPanel();
    server.use(http.post(APPROVE, () => HttpResponse.json({ result: { content: "the push failed", isError: true } })));
    fireEvent.click(await screen.findByRole("button", { name: "Approve" }));
    expect((await screen.findByRole("alert")).textContent).toBe("the push failed");
    expect(screen.queryByText(/The pull request is open/)).toBeNull();
  });

  it.each([
    [409, { error: "busy", code: "assistant_busy" }, "Another person is approving this run."],
    [409, { error: "x", code: "approval_expired" }, "This approval expired."],
    [409, { error: "x", code: "kill_switch" }, "The assistant is paused by an administrator."],
    [409, { error: "the Tenant changed after the start of the run" }, "the Tenant changed after the start of the run"],
    [404, { error: "not found" }, "This approval is not available."],
    [503, { error: "access cannot be checked now" }, "access cannot be checked now"],
  ])("names a refusal with the status %i: %o", async (status, body, text) => {
    renderPanel();
    refuse(APPROVE, status, body);
    fireEvent.click(await screen.findByRole("button", { name: "Approve" }));
    expect((await screen.findByRole("alert")).textContent).toBe(text);
    await waitFor(() => expect(approvalReads.length).toBeGreaterThan(1));
  });

  it("says that older runs are not read", async () => {
    renderPanel(approval, WRITER, [
      http.get("/api/v1/pipelines/:tenant/tasks/:task/runs", () => HttpResponse.json({ items: [], nextCursor: "more" })),
    ]);
    expect(await screen.findByText(/The page reads the newest runs only/)).toBeInTheDocument();
  });
});

describe("a follow-up approval", () => {
  const COMMIT_ONE = "d".repeat(40);
  const COMMIT_TWO = "e".repeat(40);
  const followUp = (args: Record<string, unknown> = {}) => createTaskApproval({
    tool: "update_pull_request",
    arguments: {
      repo: "https://git.example/acme/api.git", branch: "varroa/dependency-update/1", sha256: "ab".repeat(32), head: COMMIT_TWO,
      pullRequestNumber: 58, pullRequestUrl: "https://git.example/acme/api/pulls/58",
      commits: [{ sha: COMMIT_ONE, subject: "Update left-pad" }, { sha: COMMIT_TWO, subject: "Fix the lock file" }],
      files: ["package.json", "package-lock.json"], conflicts: ["package-lock.json"], insertions: 4, deletions: 1,
      ...args,
    },
  });

  it("shows the line with a link to the pull request, and no title", async () => {
    renderPanel(followUp());
    expect(await screen.findByText(/Adds 2 commits to pull request/)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "#58" })).toHaveAttribute("href", "https://git.example/acme/api/pulls/58");
    expect(screen.queryByText("Title")).toBeNull();
    expect(screen.queryByText("Text")).toBeNull();
  });

  it("lists the files in conflict first, and marks each of them", async () => {
    renderPanel(followUp({ files: ["package.json", "package-lock.json"], conflicts: ["package-lock.json", "gone.txt"] }));
    const list = await screen.findByRole("list", { name: "Changed files" });
    const rows = within(list).getAllByRole("listitem").map((li) => li.textContent);
    expect(rows).toEqual(["package-lock.json was in conflict", "gone.txt was in conflict", "package.json"]);
  });

  it("shows an address that is not a web link as text", async () => {
    renderPanel(followUp({ pullRequestUrl: "javascript:alert(1)" }));
    expect(await screen.findByText("#58")).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "#58" })).toBeNull();
  });

  it("shows a final refusal with its text and a link to the run, then drops the row", async () => {
    let decided = false;
    const text = "Another person pushed to the branch of the pull request.";
    renderPanel(followUp(), WRITER, [
      http.post(`/api/v1/assistant/approvals/${followUp().id}/approve`, () => {
        decided = true;
        return HttpResponse.json({ error: text, code: "branch_moved" }, { status: 409 });
      }),
      http.get("/api/v1/assistant/approvals", () => HttpResponse.json({
        items: [decided ? { ...followUp(), state: "approved" } : followUp()], nextCursor: "",
      })),
    ]);
    fireEvent.click(await screen.findByRole("button", { name: "Approve" }));
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe(`${text} Open the run`);
    expect(alert.closest("li")).toBeNull();
    expect(screen.getByRole("link", { name: "Open the run" })).toBeInTheDocument();
    await waitFor(() => expect(screen.queryByRole("button", { name: "Approve" })).toBeNull());
    expect(screen.getByText("No approvals are waiting.")).toBeInTheDocument();
  });
});
