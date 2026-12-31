import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse, type RequestHandler } from "msw";
import { setupServer } from "msw/node";
import { Route, Routes, useLocation } from "react-router-dom";
import { renderWithProviders } from "../../test/render-utils";
import { createAgentTask } from "../../test/agentTaskFactories";
import { createHandlers } from "../../test/handlers";
import { createPermissions, createTenantSecret, createTenantSecrets } from "../../test/factories";
import type { TenantSecretsView } from "../../types";
import { age } from "../../components/activityTimeline.util";
import TenantHome from "./TenantHome";
import PipelinePage from "./PipelinePage";

const mockFeatures = vi.fn();
vi.mock("../../context/FeaturesContext", () => ({ useFeatures: () => mockFeatures() }));
vi.mock("../../components/assistant/TargetApprovalsCard", () => ({
  TargetApprovalsCard: ({ targetRef }: { targetRef: string }) => <div>approvals of {targetRef}</div>,
}));
vi.mock("../../hooks/useEventStream", () => ({
  useEventStream: () => ({ lastEvent: null, readyState: "closed", error: null }),
}));

const server = setupServer();
let calls: string[] = [];
beforeAll(() => {
  server.listen({ onUnhandledRequest: "bypass" });
  server.events.on("request:start", ({ request }) => {
    const url = new URL(request.url);
    calls.push(url.pathname + url.search);
  });
});
beforeEach(() => {
  calls = [];
  mockFeatures.mockReturnValue({ agentTasks: false, secretsEngine: true });
});
afterEach(() => server.resetHandlers());
afterAll(() => server.close());

const SECRETS = "/api/v1/pipelines/acme/secrets";
const refused = createTenantSecret({
  id: "release-token",
  lastRefusal: {
    at: "2026-12-20T10:00:00Z", jobPath: "acme/web/main", buildNumber: 42, runId: "run-42",
    reason: "ReadRefused", text: "The engine refuses the path for this role.",
  },
});

function Search() {
  return <div data-testid="search">{useLocation().search}</div>;
}

/** renderRoute renders the two pages with the answers of one tenant. A handler of first wins. */
function renderRoute(route: string, secrets?: TenantSecretsView, tenantFolder = "acme", first: RequestHandler[] = []) {
  server.use(
    ...first,
    ...createHandlers({ secrets, permissions: createPermissions({ runners: { read: true } }) }),
    http.get("/api/v1/pipelines/:tenant", () =>
      HttpResponse.json({ items: [], runningNow: [], tenantFolder, truncated: false })),
    http.get("/api/v1/pipelines/:tenant/cell", () => HttpResponse.json({ state: "notCellHosted", canOpenCell: false })),
    http.get("/api/v1/pipelines/:tenant/locks", () => HttpResponse.json({ items: [] })),
    http.get("/api/v1/runners", () => HttpResponse.json({ items: [] })),
    http.get("/api/v1/pipelines/:tenant/jobs/:job", () => HttpResponse.json({
      tenant: "acme", tenantFolder, jobPath: "acme/web/main", kind: "pipeline", pending: false, parameters: [],
      trend: [],
      health: { bucket: "unknown", window: 10, counted: 0, passed: 0 }, dependencies: { upstream: [], downstream: [] },
    })),
    http.get("/api/v1/runs", () => HttpResponse.json({ items: [] })),
  );
  return renderWithProviders(
    <>
      <Search />
      <Routes>
        <Route path="/pipelines/:tenant" element={<TenantHome />} />
        <Route path="/pipelines/:tenant/:job" element={<PipelinePage />} />
      </Routes>
    </>,
    { route },
  );
}

describe("the Secrets tab of the tenant home", () => {
  it("shows the refusal of a build", async () => {
    renderRoute("/pipelines/acme?tab=secrets", createTenantSecrets({
      credentials: [createTenantSecret({ id: "npm-token", lastUse: { at: "2026-12-20T10:00:00Z", jobPath: "acme/web/main", buildNumber: 7 } }), refused],
    }));
    const panel = await screen.findByRole("tabpanel");
    expect(await within(panel).findByText("The engine refuses the path for this role.")).toBeInTheDocument();
    // The problems are first, and a build with no run id has no link.
    const items = within(panel).getAllByRole("listitem");
    expect(items[0]).toHaveTextContent("release-token");
    expect(items[1]).toHaveTextContent("npm-token");
    expect(within(panel).getByRole("link", { name: "web/main #42" })).toHaveAttribute("href", "/pipelines/acme/acme%2Fweb%2Fmain/run-42");
    expect(items[1]).toHaveTextContent("web/main #7");
    expect(within(items[1]).queryByRole("link")).toBeNull();
    expect(screen.getByRole("tab", { name: "Secrets, 2 credentials, 1 problem" })).toHaveAttribute("aria-selected", "true");
  });

  it("shows the lock", async () => {
    renderRoute("/pipelines/acme?tab=secrets", createTenantSecrets({ engine: "locked" }));
    const panel = await screen.findByRole("tabpanel");
    expect(await within(panel).findByText("The secrets engine is locked. An administrator must unlock it.")).toBeInTheDocument();
    expect(within(panel).getByText("deploy-key")).toBeInTheDocument();
    expect(within(screen.getByRole("region", { name: "Needs attention" })).getByText("Engine locked")).toBeInTheDocument();
  });

  it("makes no request with the feature off", async () => {
    mockFeatures.mockReturnValue({ agentTasks: false, secretsEngine: false });
    renderRoute("/pipelines/acme?tab=secrets", createTenantSecrets());
    await waitFor(() => expect(screen.getByRole("tab", { name: "Runners, 0 runners, no problems" })).toBeInTheDocument());
    expect(screen.queryByRole("tab", { name: /Secrets/ })).toBeNull();
    expect(screen.getByRole("tab", { selected: true })).toHaveTextContent("Pipelines");
    expect(calls.filter((c) => c.includes("/secrets"))).toEqual([]);
  });

  it("makes no request for a controller with no cell", async () => {
    renderRoute("/pipelines/acme", createTenantSecrets(), "");
    await screen.findByRole("tab", { name: "Runners, 0 runners, no problems" });
    expect(screen.queryByRole("tab", { name: /Secrets/ })).toBeNull();
    expect(calls.filter((c) => c.includes("/secrets"))).toEqual([]);
  });

  it("claims no count for a cluster that does not answer", async () => {
    renderRoute("/pipelines/acme?tab=secrets", createTenantSecrets({ engine: "no_answer", cluster: "member-b", credentials: [] }));
    expect(await screen.findByRole("tab", { name: "Secrets, 1 problem" })).toBeInTheDocument();
    const panel = screen.getByRole("tabpanel");
    expect(within(panel).getByText("The cluster member-b does not answer.")).toBeInTheDocument();
    expect(within(panel).queryByText("This tenant declares no credential.")).toBeNull();
  });

  it("shows the declarations of a member cluster with no engine, and blames no reference", async () => {
    renderRoute("/pipelines/acme?tab=secrets", createTenantSecrets({
      engine: "off", cluster: "member-b", credentials: [createTenantSecret({ referenceValid: false })],
    }));
    expect(await screen.findByRole("tab", { name: "Secrets, 1 credential, no problems" })).toBeInTheDocument();
    const panel = screen.getByRole("tabpanel");
    expect(within(panel).getByText("The cluster member-b has no secrets engine.")).toBeInTheDocument();
    expect(within(panel).getByText("deploy-key")).toBeInTheDocument();
    expect(screen.queryByText("Reference not valid")).toBeNull();
  });

  it("blames no reference on the core cluster with no engine object", async () => {
    renderRoute("/pipelines/acme?tab=secrets", createTenantSecrets({
      engine: "not_ready", credentials: [createTenantSecret({ referenceValid: false })],
    }));
    expect(await screen.findByRole("tab", { name: "Secrets, 1 credential, 1 problem" })).toBeInTheDocument();
    const attention = screen.getByRole("region", { name: "Needs attention" });
    expect(within(attention).getAllByRole("listitem")).toHaveLength(1);
    expect(within(attention).getByText("Engine not ready")).toBeInTheDocument();
    expect(screen.queryByText("Reference not valid")).toBeNull();
  });

  it("shows the text of an older refusal beside a bad reference, with no refusal mark", async () => {
    renderRoute("/pipelines/acme?tab=secrets", createTenantSecrets({
      credentials: [{ ...refused, referenceValid: false, lastUse: { at: "2026-12-20T11:00:00Z" } }],
    }));
    const panel = await screen.findByRole("tabpanel");
    const row = (await within(panel).findByText("release-token")).closest("li")!;
    expect(row).toHaveTextContent("The engine refuses the path for this role.");
    expect(within(row).getByText("Reference not valid")).toBeInTheDocument();
    expect(within(row).queryByText("Refused", { exact: true })).toBeNull();
  });

  it("shows a failed read in the tab only", async () => {
    renderRoute("/pipelines/acme?tab=secrets", undefined, "acme", [
      http.get(SECRETS, () => HttpResponse.json({ error: "x" }, { status: 503 })),
    ]);
    expect(await screen.findByRole("tab", { name: "Secrets, could not be read" })).toBeInTheDocument();
    expect(screen.getByText(/The secrets could not be read/)).toBeInTheDocument();
    expect(screen.queryByRole("region", { name: "Needs attention" })).toBeNull();
  });

  it("shows twenty healthy credentials first, and then all of them", async () => {
    const user = userEvent.setup();
    renderRoute("/pipelines/acme?tab=secrets", createTenantSecrets({
      credentials: Array.from({ length: 25 }, (_, i) => createTenantSecret({ id: `key-${i}` })),
    }));
    await user.click(await screen.findByRole("button", { name: "Show 5 more" }));
    expect(screen.getAllByRole("listitem")).toHaveLength(25);
  });
});

describe("the tabs of the tenant home", () => {
  it("links each problem to its tab, moves the focus, and keeps the address", async () => {
    const user = userEvent.setup();
    renderRoute("/pipelines/acme?open=web", createTenantSecrets({ credentials: [refused] }));
    const attention = await screen.findByRole("region", { name: "Needs attention" });
    await user.click(within(attention).getByRole("link", { name: "Secrets" }));
    const tab = screen.getByRole("tab", { name: /^Secrets/ });
    expect(tab).toHaveAttribute("aria-selected", "true");
    expect(tab).toHaveFocus();
    expect(screen.getByTestId("search")).toHaveTextContent("?open=web&tab=secrets");
    // The card stays above each tab.
    expect(screen.getByRole("region", { name: "Needs attention" })).toBeInTheDocument();
  });

  it("shows three problems first, and then all of them", async () => {
    const user = userEvent.setup();
    renderRoute("/pipelines/acme", createTenantSecrets({
      credentials: Array.from({ length: 5 }, (_, i) => ({ ...refused, id: `token-${i}` })),
    }));
    const attention = await screen.findByRole("region", { name: "Needs attention" });
    expect(within(attention).getByText("5 problems")).toBeInTheDocument();
    expect(within(attention).getAllByRole("listitem")).toHaveLength(3);
    await user.click(within(attention).getByRole("button", { name: "Show 2 more" }));
    expect(within(attention).getAllByRole("listitem")).toHaveLength(5);
  });

  it("removes the problems of a feature that goes off", async () => {
    const waiting = createAgentTask({ name: "waiting" });
    waiting.status.lastRun!.state = "waiting_approval";
    mockFeatures.mockReturnValue({ agentTasks: true, secretsEngine: true });
    renderRoute("/pipelines/acme", createTenantSecrets({ credentials: [refused] }), "acme", [
      http.get("/api/v1/pipelines/acme/tasks", () => HttpResponse.json({ items: [waiting] })),
    ]);
    const attention = await screen.findByRole("region", { name: "Needs attention" });
    expect(await within(attention).findByText("2 problems")).toBeInTheDocument();
    mockFeatures.mockReturnValue({ agentTasks: false, secretsEngine: false });
    // A selection renders the page again with the new features.
    await userEvent.setup().click(screen.getByRole("tab", { name: /^Locks/ }));
    expect(screen.queryByRole("tab", { name: /^(Secrets|Agent tasks)/ })).toBeNull();
    expect(screen.queryByRole("region", { name: "Needs attention" })).toBeNull();
  });

  it("shows no card with no problem", async () => {
    renderRoute("/pipelines/acme", createTenantSecrets());
    expect(await screen.findByRole("tab", { name: "Secrets, 1 credential, no problems" })).toBeInTheDocument();
    expect(screen.queryByRole("region", { name: "Needs attention" })).toBeNull();
  });

  it("sends no request for the secrets of a tenant with no cell", async () => {
    renderRoute("/pipelines/acme?tab=secrets", createTenantSecrets(), "acme", [
      http.get("/api/v1/pipelines/acme", () => HttpResponse.json({ error: "not found" }, { status: 404 })),
      http.get("/api/v1/tenants/acme", () => HttpResponse.json({ name: "acme", namespaces: [], pipelines: { profile: "p" } })),
      http.get("/api/v1/pipelines/acme/cell", () => HttpResponse.json({ state: "unplaced", reason: "CellCapReached", canOpenCell: false })),
    ]);
    const panel = await screen.findByRole("tabpanel");
    expect(panel).toHaveAccessibleName("Secrets");
    expect(within(panel).getByText("This tenant has no cell yet.")).toBeInTheDocument();
    expect(await screen.findByText(/Reason: CellCapReached/)).toBeInTheDocument();
    expect(calls.filter((c) => c.includes("/secrets"))).toEqual([]);
  });

  it("moves between the tabs with the arrow keys and keeps the focus", async () => {
    const user = userEvent.setup();
    renderRoute("/pipelines/acme", createTenantSecrets());
    await user.click(await screen.findByRole("tab", { name: /^Pipelines/ }));
    await user.keyboard("{ArrowRight}");
    expect(screen.getByRole("tab", { name: /^Secrets/ })).toHaveFocus();
    expect(screen.getByTestId("search")).toHaveTextContent("?tab=secrets");
    await user.keyboard("{End}");
    expect(screen.getByRole("tab", { name: /^Runners/ })).toHaveFocus();
    expect(screen.getByRole("tabpanel")).toHaveAccessibleName(/^Runners/);
  });

  it("shows the first tab for an address with an unknown tab", async () => {
    renderRoute("/pipelines/acme?tab=nothing", createTenantSecrets());
    expect(await screen.findByRole("tab", { selected: true })).toHaveTextContent("Pipelines");
  });
});

describe("the Secrets tab of the job page", () => {
  it("reads the uses of the job alone", async () => {
    const user = userEvent.setup();
    renderRoute("/pipelines/acme/acme%2Fweb%2Fmain", createTenantSecrets({ credentials: [refused, createTenantSecret()] }));
    await user.click(await screen.findByRole("tab", { name: "Secrets, 2 credentials, 1 problem" }));
    expect(calls).toContain(`${SECRETS}?job=acme%2Fweb%2Fmain`);
    expect(calls).not.toContain(SECRETS);
    const panel = screen.getByRole("tabpanel");
    expect(within(panel).getByRole("link", { name: "#42" })).toHaveAttribute("href", "/pipelines/acme/acme%2Fweb%2Fmain/run-42");
    expect(within(panel).getAllByText("No use by this job")).toHaveLength(2);
    expect(screen.queryByText("Triggers")).toBeNull();
    await user.click(screen.getByRole("tab", { name: "Overview" }));
    expect(screen.getByText("Triggers")).toBeInTheDocument();
  });

  it("shows a use of a branch below the job", async () => {
    renderRoute("/pipelines/acme/acme%2Fweb?tab=secrets", createTenantSecrets({
      credentials: [createTenantSecret({ lastUse: { at: "2026-12-20T10:00:00Z", jobPath: "acme/web/main", buildNumber: 7, runId: "run-7" } })],
    }), "acme", [
      http.get("/api/v1/pipelines/:tenant/jobs/:job", () => HttpResponse.json({
        tenant: "acme", tenantFolder: "acme", jobPath: "acme/web", kind: "multibranch", pending: false, parameters: [], trend: [],
        health: { bucket: "unknown", window: 10, counted: 0, passed: 0 }, dependencies: { upstream: [], downstream: [] },
      })),
    ]);
    const row = (await screen.findByText("deploy-key")).closest("li")!;
    expect(calls).toContain(`${SECRETS}?job=acme%2Fweb`);
    expect(within(row).getByRole("link", { name: "web/main #7" })).toHaveAttribute("href", "/pipelines/acme/acme%2Fweb%2Fmain/run-7");
  });

  it("shows the refusal of a build of the job", async () => {
    const at = "2026-12-20T10:00:00Z";
    const text = "The engine refuses the role for this build. The rule on ref does not match.";
    renderRoute("/pipelines/acme/acme%2Fweb%2Fmain?tab=secrets", createTenantSecrets({
      credentials: [createTenantSecret({ lastRefusal: { at, jobPath: "acme/web/main", buildNumber: 42, reason: "LoginRefused", text } })],
    }));
    const row = (await screen.findByText("deploy-key")).closest("li")!;
    expect(within(row).getByText(text)).toBeInTheDocument();
    expect(within(row).getByTitle(new Date(at).toLocaleString())).toHaveTextContent(`Refused ${age(at)}`);
  });

  it("sends the job path of a name that holds a literal %2F", async () => {
    renderRoute("/pipelines/acme/acme%2Fweb%2Ffeature%252Fx?tab=secrets", createTenantSecrets());
    await screen.findByText("deploy-key");
    expect(calls).toContain(`${SECRETS}?job=acme%2Fweb%2Ffeature%252Fx`);
    expect(calls).toContain("/api/v1/pipelines/acme/jobs/acme%2Fweb%2Ffeature%252Fx");
  });

  it("holds the assistant approvals in the tab Overview", async () => {
    const user = userEvent.setup();
    renderRoute("/pipelines/acme/acme%2Fweb%2Fmain", createTenantSecrets());
    const overview = await screen.findByRole("tabpanel");
    expect(within(overview).getByText("approvals of acme/acme/web/main")).toBeInTheDocument();
    await user.click(screen.getByRole("tab", { name: /^Secrets/ }));
    expect(screen.queryByText("approvals of acme/acme/web/main")).toBeNull();
  });

  it("shows no tab row and makes no request with the feature off", async () => {
    mockFeatures.mockReturnValue({ agentTasks: false, secretsEngine: false });
    renderRoute("/pipelines/acme/acme%2Fweb%2Fmain?tab=secrets", createTenantSecrets());
    expect(await screen.findByText("Triggers")).toBeInTheDocument();
    expect(screen.queryByRole("tablist")).toBeNull();
    expect(calls.filter((c) => c.includes("/secrets"))).toEqual([]);
  });
});
