import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { MemoryRouter, useLocation, type NavigateOptions, type To } from "react-router-dom";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { InitialEntry } from "react-router-dom";
import BuildPage, { testsSummary } from "./BuildPage";
import { ApiError } from "../../hooks/useApi";
import { DUPLICATE_RUN_NOTE, runGlyph, runGlyphLabel, runTone } from "../../components/runs/runGlyph";
import { stubFrameWidth } from "../../test/frameWidth";
import { RUN_STATE_SAMPLES } from "../../test/runStates";
import { createFollowUpApproval, createRunTask, createShortRunTask, createTaskApproval, TASK_RUN_ID } from "../../test/agentTaskFactories";
import styles from "./BuildPage.module.css";
import type { RunAgentTask, RunDetail, RunInput, RunScript, RunTestListResponse } from "../../types";
import type { AssistantApproval } from "../../types/assistant";

const mockGetRun = vi.fn();
const mockListRunArtifacts = vi.fn();
const mockListRunTests = vi.fn();
const mockListRunChanges = vi.fn();
const mockListRuns = vi.fn();
const mockCancelRun = vi.fn();
const mockRerunRun = vi.fn();
const mockProceedRunInput = vi.fn();
const mockAbortRunInput = vi.fn();
const mockDownloadRunArtifact = vi.fn();
const mockGetRunScript = vi.fn();
const mockGetRunRestart = vi.fn();
const mockReplayRun = vi.fn();
const mockRestartRun = vi.fn();
const mockListApprovals = vi.fn();
const mockApprove = vi.fn();
const mockDeny = vi.fn();

// jsdom cannot run a real EditorView. The mock view answers the text the
// test sets in editorText.
let editorText = "";
vi.mock("@codemirror/state", () => ({ EditorState: { create: vi.fn(() => ({})) } }));
vi.mock("@codemirror/view", () => ({
  EditorView: Object.assign(
    class MockEditorView {
      state = { doc: { toString: () => editorText } };
      destroy = vi.fn();
      dispatch = vi.fn();
    },
    { theme: vi.fn(() => []), updateListener: { of: vi.fn(() => []) } },
  ),
  keymap: Object.assign(vi.fn(() => []), { of: vi.fn(() => []) }),
  lineNumbers: vi.fn(() => []),
}));
vi.mock("@codemirror/commands", () => ({ defaultKeymap: [] }));
const mockUseEventStream = vi.fn(
  (
    _baseUrl?: string | null,
    _scope?: string | null,
    _eventNames?: string[],
    _options?: {
      resumeUrl?: () => string | null;
      onEvent?: (ev: { type: string; data: unknown }) => void;
    },
  ): { lastEvent: unknown; readyState: string; error: Error | null } => ({
    lastEvent: null,
    readyState: "closed",
    error: null,
  }),
);

vi.mock("../../api/client", async () => {
  const actual = await vi.importActual<typeof import("../../api/client")>("../../api/client");
  return {
    ...actual,
    getRun: (...args: unknown[]) => mockGetRun(...args),
    listRunArtifacts: (...args: unknown[]) => mockListRunArtifacts(...args),
    listRunTests: (...args: unknown[]) => mockListRunTests(...args),
    listRunChanges: (...args: unknown[]) => mockListRunChanges(...args),
    listRuns: (...args: unknown[]) => mockListRuns(...args),
    cancelRun: (...args: unknown[]) => mockCancelRun(...args),
    rerunRun: (...args: unknown[]) => mockRerunRun(...args),
    proceedRunInput: (...args: unknown[]) => mockProceedRunInput(...args),
    abortRunInput: (...args: unknown[]) => mockAbortRunInput(...args),
    downloadRunArtifact: (...args: unknown[]) => mockDownloadRunArtifact(...args),
    getRunScript: (...args: unknown[]) => mockGetRunScript(...args),
    getRunRestart: (...args: unknown[]) => mockGetRunRestart(...args),
    replayRun: (...args: unknown[]) => mockReplayRun(...args),
    restartRun: (...args: unknown[]) => mockRestartRun(...args),
    listAssistantApprovals: (...args: unknown[]) => mockListApprovals(...args),
    approveAssistantApproval: (...args: unknown[]) => mockApprove(...args),
    denyAssistantApproval: (...args: unknown[]) => mockDeny(...args),
  };
});

vi.mock("../../hooks/useEventStream", () => ({
  useEventStream: (...args: Parameters<typeof mockUseEventStream>) => mockUseEventStream(...args),
}));

const mockToast = vi.fn();
vi.mock("../../components/Toast", () => ({
  useToast: () => ({ toast: mockToast }),
}));

// canAccessTenantPipeline runs the real folder-relative matching logic; only
// usePermissions is mocked, so each test's fixture proves the actual rule
// rather than a stand-in boolean.
vi.mock("../../hooks/usePermissions", async () => {
  const actual = await vi.importActual<typeof import("../../hooks/usePermissions")>(
    "../../hooks/usePermissions",
  );
  return { ...actual, usePermissions: vi.fn() };
});
import { usePermissions } from "../../hooks/usePermissions";

/** grantTenantPipelinesWrite makes usePermissions report a "payments"
 * tenant write grant scoped to the given folder-relative job globs (no
 * globs grants the whole tenant, matching the previous test default). */
function grantTenantPipelinesWrite(jobs: string[] = []) {
  vi.mocked(usePermissions).mockReturnValue({
    data: {
      global: {},
      scopes: [],
      tenants: [{ tenant: "payments", jobs, capabilities: { pipelines: { write: true } } }],
    },
  } as unknown as ReturnType<typeof usePermissions>);
}

const mockNavigate = vi.fn();
/** The navigate function of the router, for a test that moves the address. */
const realNavigate: { current: (to: To | number, options?: NavigateOptions) => void } = { current: () => {} };
const mockUseParams = vi.fn(() => ({ tenant: "payments", job: "checkout-api/main", run: "run-1" }));
vi.mock("react-router-dom", async () => {
  const actual = await vi.importActual<typeof import("react-router-dom")>("react-router-dom");
  return {
    ...actual,
    useParams: () => mockUseParams(),
    useNavigate: () => {
      const real = actual.useNavigate();
      realNavigate.current = (to, options) => void real(to as To, options);
      return mockNavigate;
    },
  };
});

/** The node that names a stage in the graph. */
function stageNode(name: string): HTMLElement | null {
  const nav = screen.queryByRole("navigation", { name: "Stages" });
  return nav && within(nav).queryByRole("link", { name: new RegExp(`^${name}: `) });
}

function baseRun(overrides: Partial<RunDetail> = {}): RunDetail {
  return {
    runId: "run-1",
    jobPath: "checkout-api/main",
    tenantFolder: "",
    tenant: "payments",
    status: "COMPLETED",
    buildNumber: 42,
    branch: "main",
    scmRevision: "abcdef1234567890",
    result: "SUCCESS",
    startedAt: "2026-01-01T00:00:00Z",
    durationMs: 12000,
    actor: "nate",
    cause: "Push",
    logFinalized: true,
    logComplete: true,
    stages: [],
    ...overrides,
  };
}

/** renderPage returns repaint, which re-renders the page so it reads the
 * stream state the test just set. */
function renderPage(entry: InitialEntry = "/pipelines/payments/checkout-api%2Fmain/run-1") {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const tree = () => (
    <QueryClientProvider client={qc}>
      <MemoryRouter initialEntries={[entry]}>
        <BuildPage />
      </MemoryRouter>
    </QueryClientProvider>
  );
  const view = render(tree());
  return { ...view, qc, repaint: () => view.rerender(tree()) };
}

beforeEach(() => {
  vi.clearAllMocks();
  mockUseParams.mockReturnValue({ tenant: "payments", job: "checkout-api/main", run: "run-1" });
  grantTenantPipelinesWrite();
  mockListRunArtifacts.mockResolvedValue({ items: [] });
  mockListRunTests.mockResolvedValue({ items: [], totals: { total: 0, failed: 0, skipped: 0 }, cases: [] });
  mockListRunChanges.mockResolvedValue({ items: [] });
  mockListRuns.mockResolvedValue({ items: [] });
  mockUseEventStream.mockReturnValue({ lastEvent: null, readyState: "closed", error: null });
  mockGetRunScript.mockResolvedValue({
    script: "",
    loadedScripts: {},
    definitionKind: "script",
    replayable: false,
    reason: "not a cell run",
  });
  mockGetRunRestart.mockResolvedValue({ restartable: false, stages: [], reason: "not-declarative" });
  mockListApprovals.mockResolvedValue({ items: [] });
});

/** logStreamCall returns the arguments of the last useEventStream call for
 * the run log stream, which the tenant run stream does not share. */
function logStreamCall(): Parameters<typeof mockUseEventStream> {
  const calls = mockUseEventStream.mock.calls.filter((args) => args[1] === "run:run-1");
  const args = calls[calls.length - 1];
  if (!args) throw new Error("useEventStream was not called for the run log stream");
  return args;
}

/** logFrame hands the page one log frame the way the hook's onEvent does. */
function logFrame(frame: { type: string; data: unknown }) {
  const options = logStreamCall()[3];
  if (!options?.onEvent) throw new Error("useEventStream was not called with an onEvent option");
  options.onEvent(frame);
}

/** tenantStreamCall returns the arguments of the last useEventStream call for the tenant run stream. */
function tenantStreamCall(): Parameters<typeof mockUseEventStream> {
  const calls = mockUseEventStream.mock.calls.filter((args) => args[1] === "pipelines:payments");
  const args = calls[calls.length - 1];
  if (!args) throw new Error("useEventStream was not called for the tenant run stream");
  return args;
}

/** runFrames delivers each frame through the tenant stream's onEvent, in one act, as a burst does. */
async function runFrames(...frames: { type: string; data: unknown }[]) {
  const options = tenantStreamCall()[3];
  if (!options?.onEvent) throw new Error("useEventStream was not called with an onEvent option");
  const onEvent = options.onEvent;
  await act(async () => {
    for (const frame of frames) onEvent(frame);
  });
}

/** tenantStreamReady sets the readyState of the tenant run stream and holds every other stream closed. */
function tenantStreamReady(readyState: string) {
  mockUseEventStream.mockImplementation((_baseUrl, scope) =>
    scope === "pipelines:payments"
      ? { lastEvent: null, readyState, error: null }
      : { lastEvent: null, readyState: "closed", error: null },
  );
}

describe("BuildPage — test cases and the test report", () => {
  /** A tests read whose cases list holds two failed rows and one skipped row.
   * The skipped row sorts first by name, so an order check proves that the
   * page keeps the response order. */
  function testsRead(overrides: Partial<RunTestListResponse> = {}): RunTestListResponse {
    return {
      items: [],
      totals: { total: 12, failed: 2, skipped: 1 },
      cases: [
        {
          suite: "unit",
          className: "com.example.ZedTest",
          name: "zeta",
          status: "FAILED",
          durationMs: 1200,
          errorDetails: "expected 1 but was 2",
          caseKey: "com.example.ZedTest/zeta",
        },
        {
          suite: "unit",
          className: "com.example.MidTest",
          name: "mu",
          status: "FAILED",
          caseKey: "com.example.MidTest/mu",
        },
        {
          suite: "unit",
          className: "com.example.AlphaTest",
          name: "alpha",
          status: "SKIPPED",
          caseKey: "com.example.AlphaTest/alpha",
        },
      ],
      ...overrides,
    };
  }

  async function openTestsTab() {
    await screen.findByText(/Build #42/);
    fireEvent.click(screen.getByRole("tab", { name: /^Tests/ }));
  }

  it("renders the totals line above the case rows, in the response order", async () => {
    mockGetRun.mockResolvedValue(baseRun({ result: "FAILURE" }));
    mockListRunTests.mockResolvedValue(testsRead());
    renderPage();
    await openTestsTab();

    const caseTable = await screen.findByRole("table", { name: "Test cases" });
    const totals = screen.getByText("12 tests: 2 failed, 1 skipped, 9 passed");
    expect(totals.compareDocumentPosition(caseTable)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);

    // The suite header row holds a row header; the body rows do not.
    const rows = within(caseTable)
      .getAllByRole("row")
      .filter((r) => within(r).queryByRole("rowheader") === null)
      .slice(1);
    expect(rows.map((r) => within(r).getAllByRole("cell")[1].textContent)).toEqual(["zeta", "mu", "alpha"]);
    const first = within(rows[0]).getAllByRole("cell").map((c) => c.textContent);
    expect(first).toEqual(["com.example.ZedTest", "zeta", "FAILED", "1s", "expected 1 but was 2"]);
    // A value the record omits renders nothing.
    const second = within(rows[1]).getAllByRole("cell").map((c) => c.textContent);
    expect(second[3]).toBe("");
    expect(second[4]).toBe("");
    // The fixture holds one suite, so one header row names it.
    expect(within(caseTable).getAllByRole("rowheader").map((h) => h.textContent)).toEqual(["unit"]);
  });

  it("puts each suite in a header row and hides the class column when each suite holds one class", async () => {
    mockGetRun.mockResolvedValue(baseRun({ result: "FAILURE" }));
    mockListRunTests.mockResolvedValue(
      testsRead({
        items: [],
        cases: [
          {
            suite: "github.com/x/alpha",
            className: "github.com/x/alpha",
            name: "TestA",
            status: "FAILED",
            caseKey: "github.com/x/alpha/TestA",
          },
          {
            suite: "github.com/x/beta",
            className: "github.com/x/beta",
            name: "TestB",
            status: "SKIPPED",
            caseKey: "github.com/x/beta/TestB",
          },
        ],
      }),
    );
    renderPage();
    await openTestsTab();

    const caseTable = await screen.findByRole("table", { name: "Test cases" });
    expect(within(caseTable).queryByRole("columnheader", { name: "Class" })).toBeNull();
    expect(within(caseTable).getAllByRole("columnheader")[0].textContent).toBe("Test");
    expect(within(caseTable).getAllByRole("rowheader").map((h) => h.textContent)).toEqual([
      "github.com/x/alpha",
      "github.com/x/beta",
    ]);
  });

  it("puts each tests-tab table in a horizontal scroll container", async () => {
    mockGetRun.mockResolvedValue(baseRun({ result: "FAILURE" }));
    mockListRunTests.mockResolvedValue(testsRead());
    renderPage();
    await openTestsTab();

    const caseTable = await screen.findByRole("table", { name: "Test cases" });
    expect(caseTable.parentElement?.className).toMatch(/tableScroll/);
  });

  it("links each case row to that case's history with the encoded case key", async () => {
    mockGetRun.mockResolvedValue(baseRun({ result: "FAILURE" }));
    mockListRunTests.mockResolvedValue(testsRead());
    renderPage();
    await openTestsTab();

    const link = await screen.findByRole("link", { name: "zeta" });
    expect(link).toHaveAttribute(
      "href",
      "/pipelines/payments/checkout-api%2Fmain/tests/com.example.ZedTest%2Fzeta",
    );
  });

  it("shows no case table for an empty cases list", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    mockListRunTests.mockResolvedValue(testsRead({ cases: [] }));
    renderPage();
    await openTestsTab();

    expect(await screen.findByText("12 tests: 2 failed, 1 skipped, 9 passed")).toBeInTheDocument();
    expect(screen.queryByRole("table", { name: "Test cases" })).toBeNull();
  });

  it("names the report path and size, and downloads it through the artifact path", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    mockListRunTests.mockResolvedValue(
      testsRead({ report: { path: ".varroa/tests.json", sizeBytes: 2048, caseCount: 40, downloadable: true } }),
    );
    mockDownloadRunArtifact.mockResolvedValue(new Blob(["{}"]));
    const { createObjectURL, revokeObjectURL } = URL;
    URL.createObjectURL = vi.fn(() => "blob:report");
    URL.revokeObjectURL = vi.fn();
    // jsdom does not implement a navigation, so the anchor click does nothing.
    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    renderPage();
    await openTestsTab();

    expect(await screen.findByText(".varroa/tests.json")).toBeInTheDocument();
    expect(screen.getByText("2048 bytes")).toBeInTheDocument();
    const download = screen.getByRole("button", { name: "Download" });
    expect(download).not.toBeDisabled();
    fireEvent.click(download);
    await vi.waitFor(() => expect(mockDownloadRunArtifact).toHaveBeenCalledWith("run-1", ".varroa/tests.json"));
    await vi.waitFor(() => expect(URL.revokeObjectURL).toHaveBeenCalledWith("blob:report"));
    expect(click).toHaveBeenCalledTimes(1);
    click.mockRestore();
    URL.createObjectURL = createObjectURL;
    URL.revokeObjectURL = revokeObjectURL;
  });

  it("disables the report download, with an explanation, when the report is local", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    mockListRunTests.mockResolvedValue(
      testsRead({ report: { path: ".varroa/tests.json", sizeBytes: 10, caseCount: 0, downloadable: false } }),
    );
    renderPage();
    await openTestsTab();

    const download = await screen.findByRole("button", { name: "Download" });
    expect(download).toBeDisabled();
    expect(download).toHaveAttribute("title", "Stored locally by Jenkins; not downloadable");
  });

  it("shows no report line when the read carries no report", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    mockListRunTests.mockResolvedValue(testsRead());
    renderPage();
    await openTestsTab();

    await screen.findByText("12 tests: 2 failed, 1 skipped, 9 passed");
    expect(screen.queryByText("Test report")).toBeNull();
    expect(screen.queryByRole("button", { name: "Download" })).toBeNull();
  });
});

describe("BuildPage — quality summary", () => {
  it("shows the Quality card above the tabs without opening a tab", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({
        quality: {
          coverage: [{ id: "jacoco", name: "jacoco", line: { covered: 812, total: 1000, percent: 81.2 } }],
        },
      }),
    );
    renderPage();
    await screen.findByText(/Build #42/);
    const quality = screen.getByText("Quality");
    const tabs = screen.getByRole("tablist", { name: "Run output" });
    expect(quality.compareDocumentPosition(tabs) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.getByText("81.2%")).toBeInTheDocument();
  });

  it("shows no Quality card when the run has no quality", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage();
    await screen.findByText(/Build #42/);
    expect(screen.queryByText("Quality")).toBeNull();
  });
});

describe("BuildPage — record and recovery states", () => {
  it("renders the forbidden state", async () => {
    mockGetRun.mockRejectedValue(new ApiError(403, "forbidden"));
    renderPage();
    expect(await screen.findByText("Access denied")).toBeInTheDocument();
  });

  it("renders a generic error state", async () => {
    mockGetRun.mockRejectedValue(new ApiError(500, "boom"));
    renderPage();
    expect(await screen.findByText("Unable to load page")).toBeInTheDocument();
  });

  it("renders the 503 record-store-off state", async () => {
    mockGetRun.mockRejectedValue(new ApiError(503, "record store not configured"));
    renderPage();
    expect(await screen.findByText("Pipeline history is off")).toBeInTheDocument();
  });

  it("renders the header duration in the format the tenant table uses", async () => {
    mockGetRun.mockResolvedValue(baseRun({ durationMs: 600_000 }));
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.getByText("10m 0s")).toBeInTheDocument();
    expect(screen.queryByText("600s")).not.toBeInTheDocument();
  });

  it("renders the four tabs, the disabled download, and the tests notice", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    mockListRunArtifacts.mockResolvedValue({
      items: [
        { path: "build/out.jar", sizeBytes: 100, downloadable: true },
        { path: "build/local.log", sizeBytes: 50, downloadable: false },
      ],
    });
    mockListRunTests.mockResolvedValue({
      items: [],
      totals: { total: 10, failed: 1, skipped: 0 },
      cases: [],
    });
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.getByRole("tab", { name: /^Log/ })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("tab", { name: /^Artifacts/ }));
    expect(await screen.findByText("build/out.jar")).toBeInTheDocument();
    const downloadButtons = screen.getAllByRole("button", { name: "Download" });
    expect(downloadButtons[1]).toBeDisabled();
    expect(downloadButtons[0]).not.toBeDisabled();

    fireEvent.click(screen.getByRole("tab", { name: /^Tests/ }));
    expect(await screen.findByText(/Failed and skipped cases only, at most 500/)).toBeInTheDocument();
    expect(screen.getByText(/test report holds every case/)).toBeInTheDocument();
    expect(screen.getByText("10 tests: 1 failed, 0 skipped, 9 passed")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("tab", { name: /^Changes/ }));
  });

  it("shows the totals line and no suite table for a run with no suite row", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    mockListRunTests.mockResolvedValue({
      items: [],
      totals: { total: 11746, failed: 0, skipped: 756 },
      cases: [],
    });
    renderPage();
    await screen.findByText(/Build #42/);
    fireEvent.click(screen.getByRole("tab", { name: /^Tests/ }));

    expect(await screen.findByText("11746 tests: 0 failed, 756 skipped, 10990 passed")).toBeInTheDocument();
    expect(screen.queryByRole("table", { name: "Test suites" })).toBeNull();
  });

  it("hides the totals line and shows the error notice when the tests read fails", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    mockListRunTests.mockRejectedValue(new ApiError(500, "boom"));
    renderPage();
    await screen.findByText(/Build #42/);
    fireEvent.click(screen.getByRole("tab", { name: /^Tests/ }));

    expect(await screen.findByText("The run's test results could not be loaded.")).toBeInTheDocument();
    expect(screen.queryByText(/^\d+ tests?:/)).toBeNull();
    expect(screen.queryByText("The run reported no test results.")).toBeNull();
  });

  it("states that the run reported no test results when items is empty", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    mockListRunTests.mockResolvedValue({ items: [], cases: [] });
    renderPage();
    await screen.findByText(/Build #42/);
    fireEvent.click(screen.getByRole("tab", { name: /^Tests/ }));

    expect(await screen.findByText("The run reported no test results.")).toBeInTheDocument();
  });

  it("renders the suite table in response order below the case table", async () => {
    mockGetRun.mockResolvedValue(baseRun({ result: "FAILURE" }));
    mockListRunTests.mockResolvedValue({
      items: [
        { suite: "zeta", total: 4, failed: 2, skipped: 0 },
        { suite: "alpha", total: 3, failed: 0, skipped: 1 },
      ],
      totals: { total: 7, failed: 2, skipped: 1 },
      cases: [
        { suite: "zeta", className: "com.example.ZedTest", name: "zeta", status: "FAILED", caseKey: "com.example.ZedTest/zeta" },
      ],
    });
    renderPage();
    await screen.findByText(/Build #42/);
    fireEvent.click(screen.getByRole("tab", { name: /^Tests/ }));

    const caseTable = await screen.findByRole("table", { name: "Test cases" });
    const suiteTable = screen.getByRole("table", { name: "Test suites" });
    expect(caseTable.compareDocumentPosition(suiteTable)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    expect(screen.getByText("At most 500 suites.")).toBeInTheDocument();
    const rows = within(suiteTable)
      .getAllByRole("row")
      .slice(1)
      .map((r) => within(r).getAllByRole("cell").map((c) => c.textContent));
    expect(rows).toEqual([
      ["zeta", "4", "2", "0"],
      ["alpha", "3", "0", "1"],
    ]);
  });

  it("shows no totals count in the tab label when totals are absent", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    mockListRunTests.mockResolvedValue({ items: [], cases: [] });
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.getByRole("tab", { name: "Tests" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("tab", { name: /^Tests/ }));
    expect(await screen.findByText("The run reported no test results.")).toBeInTheDocument();
  });
});

describe("testsSummary", () => {
  it("names the run as having no results when totals are absent", () => {
    expect(testsSummary(undefined)).toBe("The run reported no test results.");
  });

  it("uses the singular noun for one test", () => {
    expect(testsSummary({ total: 1, failed: 0, skipped: 0 })).toBe("1 test: 0 failed, 0 skipped, 1 passed");
  });

  it("clamps the passed count at zero", () => {
    expect(testsSummary({ total: 2, failed: 2, skipped: 1 })).toBe("2 tests: 2 failed, 1 skipped, 0 passed");
  });
});

describe("BuildPage — pending and not-found states", () => {
  beforeEach(() => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("shows Requested, then Not started after 60 seconds, while still polling", async () => {
    mockGetRun.mockRejectedValue(new ApiError(404, "not found"));
    renderPage({ pathname: "/pipelines/payments/checkout-api%2Fmain/run-1", state: { requested: true } });

    expect(await screen.findByText("Requested")).toBeInTheDocument();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(61_000);
    });
    expect(screen.getByText("Not started")).toBeInTheDocument();
    expect(screen.getByText("The reason is not available.")).toBeInTheDocument();
    expect(mockGetRun.mock.calls.length).toBeGreaterThan(15);
  });

  it("shows not-found with a hint on a cold load, and replaces it when a record arrives", async () => {
    mockGetRun.mockRejectedValue(new ApiError(404, "not found"));
    renderPage();

    expect(await screen.findByText("Run not found")).toBeInTheDocument();
    expect(screen.getByText("This run may still be starting.")).toBeInTheDocument();

    mockGetRun.mockResolvedValue(baseRun());
    await act(async () => {
      await vi.advanceTimersByTimeAsync(9_000);
    });
    expect(await screen.findByText(/Build #42/)).toBeInTheDocument();
  });

  it("shows the interrupted banner with a retry link, and disables re-run once a retry exists", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({ result: "INTERRUPTED", interruptedReason: "node lost", retryRunId: "run-2" }),
    );
    renderPage();
    await screen.findByText(/Build #42/);
    expect(screen.getByText(/Interrupted: node lost/)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "View retry" })).toHaveAttribute(
      "href",
      "/pipelines/payments/checkout-api%2Fmain/run-2",
    );
    expect(screen.getByRole("button", { name: /Re-run/ })).toBeDisabled();
  });

  it("disables Re-run with the reason for a run with a password parameter", async () => {
    mockGetRun.mockResolvedValue(baseRun({ rerunRefusal: "masked-parameter" }));
    renderPage();
    await screen.findByText(/Build #42/);
    const button = screen.getByRole("button", { name: /Re-run/ });
    expect(button).toBeDisabled();
    expect(button).toHaveAccessibleDescription(/does not store the value of a password parameter/);
    expect(screen.getAllByText(/varroactl run/)).toHaveLength(1);
  });

  it("names the refusal once, in the banner, for an interrupted run with a password parameter", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({ result: "INTERRUPTED", interruptedReason: "cell-lost", rerunRefusal: "masked-parameter" }),
    );
    renderPage();
    await screen.findByText(/Build #42/);
    const alert = screen.getByText(/Interrupted: cell-lost/).closest("[role=alert]") as HTMLElement;
    expect(within(alert).getByText(/does not store the value of a password parameter/)).toBeInTheDocument();
    expect(screen.getAllByText(/does not store the value of a password parameter/)).toHaveLength(1);
    expect(screen.getByRole("button", { name: /Re-run/ })).toHaveAccessibleDescription(/password parameter/);
  });

  it("names no refusal for a run with a retry", async () => {
    mockGetRun.mockResolvedValue(baseRun({ rerunRefusal: "masked-parameter", retryRunId: "run-2" }));
    renderPage();
    await screen.findByText(/Build #42/);
    expect(screen.getByRole("button", { name: /Re-run/ })).toBeDisabled();
    expect(screen.queryByText(/password parameter/)).not.toBeInTheDocument();
  });

  it("names the cause of a cell roll beside the interrupted reason", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({ result: "INTERRUPTED", interruptedReason: "cell-rolled", interruptedDetail: "MiteUnreachable" }),
    );
    renderPage();
    await screen.findByText(/Build #42/);
    expect(screen.getByText("Interrupted: cell-rolled (MiteUnreachable).")).toBeInTheDocument();
  });

  it("names the restart cause of a lost cell beside the interrupted reason", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({ result: "INTERRUPTED", interruptedReason: "cell-lost", interruptedDetail: "RestartRequested" }),
    );
    renderPage();
    await screen.findByText(/Build #42/);
    expect(screen.getByText("Interrupted: cell-lost (RestartRequested).")).toBeInTheDocument();
  });

  it("shows the interrupted banner's fallback text when the run carries no reason", async () => {
    mockGetRun.mockResolvedValue(baseRun({ result: "INTERRUPTED" }));
    renderPage();
    await screen.findByText(/Build #42/);
    expect(screen.getByText("Interrupted: reason not available.")).toBeInTheDocument();
  });

  it("names a build that never started when the interrupted run holds no start time", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({ result: "INTERRUPTED", interruptedReason: "cell-rolled", buildNumber: undefined, startedAt: undefined }),
    );
    renderPage();
    await screen.findByText(/Interrupted: cell-rolled/);
    expect(screen.getByText("The build never started on the cell.")).toBeInTheDocument();
    expect(
      screen.getByText("Re-run starts with each parameter's declared default."),
    ).toBeInTheDocument();
  });

  it("says neither sentence for an interrupted run that started, even with no build number", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({ result: "INTERRUPTED", interruptedReason: "no-heartbeat", buildNumber: undefined }),
    );
    renderPage();
    await screen.findByText(/Interrupted: no-heartbeat/);
    expect(screen.queryByText("The build never started on the cell.")).not.toBeInTheDocument();
    expect(
      screen.queryByText("Re-run starts with each parameter's declared default."),
    ).not.toBeInTheDocument();
  });
});

describe("BuildPage — log stream resume", () => {
  function latestResumeUrl(): () => string | null {
    const options = logStreamCall()[3];
    if (!options?.resumeUrl) throw new Error("useEventStream was not called with a resumeUrl option");
    return options.resumeUrl;
  }

  it("passes useEventStream a resumeUrl with no offset before any log frame arrives", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage();
    await screen.findByText(/Build #42/);

    expect(latestResumeUrl()()).toBe("/api/v1/runs/run-1/log");
  });

  it("carries one byte past the last line frame from the last line frame on reconnect", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    const { repaint } = renderPage();
    await screen.findByText(/Build #42/);

    await act(async () => {
      logFrame({ type: "line", data: { n: 7, off: 512, ts: 1700000000000, text: "building" } });
    });
    await act(async () => {
      repaint();
    });

    expect(latestResumeUrl()()).toBe("/api/v1/runs/run-1/log?from=513&fromLine=8");
  });

  it("keeps no resume offset when a gap frame arrives before any line frame", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    const { repaint } = renderPage();
    await screen.findByText(/Build #42/);

    await act(async () => {
      logFrame({ type: "gap", data: { seq: 4, off: 900 } });
    });
    await act(async () => {
      repaint();
    });

    expect(latestResumeUrl()()).toBe("/api/v1/runs/run-1/log");
  });

  it("keeps fromLine and the line watermark across a gap frame before the last line", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    const { repaint } = renderPage();
    await screen.findByText(/Build #42/);

    await act(async () => {
      logFrame({ type: "line", data: { n: 7, off: 512, ts: 1700000000000, text: "building" } });
      logFrame({ type: "gap", data: { seq: 4, off: 0 } });
    });
    await act(async () => {
      repaint();
    });

    expect(latestResumeUrl()()).toBe("/api/v1/runs/run-1/log?from=513&fromLine=8");
  });

  it("keeps the line watermark when a gap frame lies past the last line", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    const { repaint } = renderPage();
    await screen.findByText(/Build #42/);

    await act(async () => {
      logFrame({ type: "line", data: { n: 7, off: 512, ts: 1700000000000, text: "building" } });
      logFrame({ type: "gap", data: { seq: 4, off: 900 } });
    });
    await act(async () => {
      repaint();
    });

    expect(latestResumeUrl()()).toBe("/api/v1/runs/run-1/log?from=513&fromLine=8");
  });

  it("closes the run log stream on the end frame, so the page stops reconnecting", async () => {
    mockGetRun.mockResolvedValue(baseRun({ status: "RUNNING", result: undefined }));
    const { repaint } = renderPage();
    await screen.findByText(/Build #42/);
    expect(logStreamCall()[0]).toBe("/api/v1/runs/run-1/log");

    await act(async () => {
      logFrame({ type: "end", data: { result: "SUCCESS", logComplete: true } });
    });
    await act(async () => {
      repaint();
    });

    // A null base URL keeps the hook closed, so it mints no further ticket and
    // the page never resumes a log that already ended.
    expect(logStreamCall()[0]).toBeNull();
  });
});

describe("BuildPage — stage rail identity across re-renders", () => {
  it("keeps a live-merged stage across an unrelated re-render when the run has no stage list yet", async () => {
    mockGetRun.mockResolvedValue(baseRun({ stages: undefined, status: "RUNNING" }));
    renderPage();
    await screen.findByText(/Build #42/);

    // The log stream delivers the stage frame through onEvent, as the hook does.
    act(() => {
      logFrame({
        type: "stage",
        data: { stageId: "s1", name: "Build", status: "IN_PROGRESS", startOffset: 0, startLine: 0 },
      });
    });
    expect(stageNode("Build")).toBeInTheDocument();

    // A later, unrelated re-render must not wipe the stage the live frame
    // already merged.
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /Shortcuts/ }));
    });
    expect(stageNode("Build")).toBeInTheDocument();
  });

  it("merges a stage frame that line frames follow in one burst of the log stream", async () => {
    mockGetRun.mockResolvedValue(baseRun({ stages: [], status: "RUNNING" }));
    renderPage();
    await screen.findByText(/Build #42/);

    act(() => {
      logFrame({
        type: "stage",
        data: { stageId: "s1", name: "Build", status: "IN_PROGRESS", startOffset: 0, startLine: 0 },
      });
      logFrame({ type: "line", data: { n: 1, off: 0, ts: 1700000000000, text: "one" } });
      logFrame({ type: "line", data: { n: 2, off: 4, ts: 1700000000001, text: "two" } });
    });
    expect(stageNode("Build")).toBeInTheDocument();
  });
});

describe("BuildPage — folder-relative write authorization", () => {
  it("renders Cancel and Re-run for a run inside the granted folder", async () => {
    grantTenantPipelinesWrite(["checkout-api/**"]);
    mockGetRun.mockResolvedValue(
      baseRun({ tenantFolder: "payments", jobPath: "payments/checkout-api/main", status: "RUNNING" }),
    );
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.getByRole("button", { name: /Cancel/ })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /Re-run/ })).toBeInTheDocument();
  });

  it("hides Cancel and Re-run for a run outside the granted folder", async () => {
    grantTenantPipelinesWrite(["other/**"]);
    mockGetRun.mockResolvedValue(
      baseRun({ tenantFolder: "payments", jobPath: "payments/checkout-api/main", status: "RUNNING" }),
    );
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.queryByRole("button", { name: /Cancel/ })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Re-run/ })).not.toBeInTheDocument();
  });

  it("renders Cancel and Re-run for a synthetic tenant via a namespace-scoped grant, even though the URL tenant segment is only the controller name", async () => {
    mockUseParams.mockReturnValue({ tenant: "ci", job: "main", run: "run-1" });
    vi.mocked(usePermissions).mockReturnValue({
      data: {
        global: {},
        scopes: [{ namespaces: ["team-pay"], capabilities: { pipelines: { write: true } }, tenants: [] }],
        tenants: [],
      },
    } as unknown as ReturnType<typeof usePermissions>);
    mockGetRun.mockResolvedValue(
      baseRun({ tenantFolder: "", tenant: "team-pay/ci", jobPath: "main", status: "RUNNING" }),
    );
    renderPage("/pipelines/ci/main/run-1");
    await screen.findByText(/Build #42/);

    expect(screen.getByRole("button", { name: /Cancel/ })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /Re-run/ })).toBeInTheDocument();
  });

  it("hides Cancel and Re-run for a run tenanted team-b opened under /pipelines/team-a/..., when the caller writes only team-a", async () => {
    mockUseParams.mockReturnValue({ tenant: "team-a", job: "checkout-api/main", run: "run-1" });
    vi.mocked(usePermissions).mockReturnValue({
      data: {
        global: {},
        scopes: [],
        tenants: [{ tenant: "team-a", jobs: [], capabilities: { pipelines: { write: true } } }],
      },
    } as unknown as ReturnType<typeof usePermissions>);
    mockGetRun.mockResolvedValue(
      baseRun({ tenantFolder: "team-b", tenant: "team-b", jobPath: "team-b/checkout-api/main", status: "RUNNING" }),
    );
    renderPage("/pipelines/team-a/checkout-api%2Fmain/run-1");
    await screen.findByText(/Build #42/);

    expect(screen.queryByRole("button", { name: /Cancel/ })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Re-run/ })).not.toBeInTheDocument();
  });
});

describe("BuildPage — a refused build trigger", () => {
  function triggerFailedRun(reasonCode: string): RunDetail {
    return baseRun({
      result: "TRIGGER_FAILED",
      buildNumber: undefined,
      durationMs: undefined,
      startedAt: undefined,
      triggerError: "trigger build checkout-api/main: HTTP 404: no such job",
      triggerReasonCode: reasonCode,
    });
  }

  const sentences: Array<[string, string]> = [
    ["JOB_NOT_FOUND", "The job does not exist on the controller."],
    ["JOB_NOT_BUILDABLE", "The job cannot start a build."],
    ["TRIGGER_REJECTED", "The controller refused the trigger."],
    ["TRIGGER_UNREACHABLE", "The trigger did not reach the controller's Jenkins."],
    ["CLAIM_EXPIRED", "The build did not get a build number in time."],
    ["CLAIM_ABANDONED", "The build got a build number, but it did not start in time."],
    ["FENCED", "The controller that received the trigger no longer hosts this tenant."],
    ["CROSS_TENANT", "Another tenant may not start this job."],
    ["INVALID_KEY", "The build request was not valid."],
    ["THROTTLED", "The record store refused the build because of a limit."],
    ["NOT_HOME", "The job moved to another cell before the build started."],
    ["A_FUTURE_CODE", "The controller refused the trigger."],
  ];

  it.each(sentences)("names the reason for %s", async (reasonCode, sentence) => {
    mockGetRun.mockResolvedValue(triggerFailedRun(reasonCode));
    renderPage();

    expect(await screen.findByText(sentence)).toBeInTheDocument();
    expect(
      screen.getByText("trigger build checkout-api/main: HTTP 404: no such job"),
    ).toBeInTheDocument();
    expect(screen.queryByText(/Build #/)).not.toBeInTheDocument();
    expect(screen.queryByRole("navigation", { name: "Stages" })).not.toBeInTheDocument();
  });

  it("says that Re-run starts with each declared default", async () => {
    mockGetRun.mockResolvedValue(triggerFailedRun("JOB_NOT_FOUND"));
    renderPage();

    expect(await screen.findByText(/declared default/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /Re-run/ })).toBeInTheDocument();
  });

  it("replaces the requested state as soon as the record arrives", async () => {
    mockGetRun.mockResolvedValue(triggerFailedRun("JOB_NOT_FOUND"));
    renderPage({ pathname: "/pipelines/payments/checkout-api%2Fmain/run-1", state: { requested: true } });

    expect(await screen.findByText("The job does not exist on the controller.")).toBeInTheDocument();
    expect(screen.queryByText("Requested")).not.toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Not started" })).not.toBeInTheDocument();
  });

  it("shows the same card on a cold load", async () => {
    mockGetRun.mockResolvedValue(triggerFailedRun("TRIGGER_REJECTED"));
    renderPage();

    expect(await screen.findByText("The controller refused the trigger.")).toBeInTheDocument();
    expect(screen.queryByText("Run not found")).not.toBeInTheDocument();
  });
});

/** LocationProbe writes the router's current search string into the DOM. */
function LocationProbe() {
  const location = useLocation();
  return <div data-testid="location">{location.search}</div>;
}

function renderWithProbe(entry: InitialEntry) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter initialEntries={[entry]}>
        <BuildPage />
        <LocationProbe />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe("BuildPage — orientation", () => {
  it("renders the trail from the tenant to the build", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({ tenantFolder: "payments", jobPath: "payments/checkout-api/main" }),
    );
    renderPage();
    await screen.findByText(/Build #42/);

    const trail = screen.getByRole("navigation", { name: "Job path" });
    expect(within(trail).getByRole("link", { name: "payments" })).toHaveAttribute("href", "/pipelines/payments");
    expect(within(trail).getByRole("link", { name: "checkout-api" })).toHaveAttribute(
      "href",
      "/pipelines/payments?open=checkout-api",
    );
    expect(within(trail).getByRole("link", { name: "main" })).toHaveAttribute(
      "href",
      "/pipelines/payments/payments%2Fcheckout-api%2Fmain",
    );
    expect(within(trail).getByText("#42")).toHaveAttribute("aria-current", "page");
  });

  it("names the build in the heading and the state first in the document title", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage();
    expect(await screen.findByRole("heading", { level: 1, name: "main · Build #42" })).toBeInTheDocument();
    await waitFor(() => expect(document.title).toBe("Passed · #42 checkout-api/main · payments"));
  });

  it("names a run that a cancel ended in the queue without a build number", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({
        result: "ABORTED",
        buildNumber: undefined,
        startedAt: undefined,
        durationMs: undefined,
        cancelledBy: "alice@example.com",
        logFinalized: false,
        logComplete: undefined,
      }),
    );
    const { container } = renderPage();

    expect(
      await screen.findByRole("heading", { level: 1, name: "main · Build cancelled before it started" }),
    ).toBeInTheDocument();
    const trail = screen.getByRole("navigation", { name: "Job path" });
    expect(within(trail).getByText("Cancelled")).toHaveAttribute("aria-current", "page");
    expect(container.querySelector(`.${styles.statusPill}`)).toHaveTextContent("Aborted");
    expect(screen.getByText("Cancelled by alice@example.com")).toBeInTheDocument();
    expect(screen.queryByText(/#\?/)).not.toBeInTheDocument();
    await waitFor(() => expect(document.title).toBe("Aborted · checkout-api/main · payments"));
  });

  it("keeps the build heading for an aborted build that started with no build number", async () => {
    mockGetRun.mockResolvedValue(baseRun({ result: "ABORTED", buildNumber: undefined }));
    renderPage();

    expect(await screen.findByRole("heading", { level: 1, name: "main · Build #?" })).toBeInTheDocument();
    const trail = screen.getByRole("navigation", { name: "Job path" });
    expect(within(trail).getByText("#?")).toHaveAttribute("aria-current", "page");
  });

  it("starts the document title with Running while the build runs", async () => {
    mockGetRun.mockResolvedValue(baseRun({ status: "RUNNING", result: undefined }));
    renderPage();
    await screen.findByText(/Build #42/);
    await waitFor(() => expect(document.title).toMatch(/^Running · #42 /));
  });

  it.each(RUN_STATE_SAMPLES.filter((s) => s.name !== "WAITING" && s.name !== "TRIGGER_FAILED"))(
    "shows the %s state as the pill with its word and the tone class of its state",
    async (sample) => {
      const glyph = runGlyph(sample);
      mockGetRun.mockResolvedValue(baseRun({ status: sample.status, result: sample.result }));
      const { container } = renderPage();
      await screen.findByText(/Build #42/);
      const pill = container.querySelector(`.${styles.statusPill}`);
      expect(pill).toHaveTextContent(runGlyphLabel(glyph));
      expect(pill).toHaveClass(styles[`tone_${runTone(glyph)}`]);
    },
  );

  it("colours the trigger-failed card with the Not started tone", async () => {
    mockGetRun.mockResolvedValue(baseRun({ status: "COMPLETED", result: "TRIGGER_FAILED" }));
    renderPage();
    const card = (await screen.findByText("Build not started")).closest('[role="alert"]');
    expect(card).toHaveClass(styles[`tone_${runTone("notStarted")}`]);
  });

  it("colours the interrupted banner with the Interrupted tone", async () => {
    mockGetRun.mockResolvedValue(baseRun({ status: "COMPLETED", result: "INTERRUPTED" }));
    const { container } = renderPage();
    await screen.findByText(/Build #42/);
    expect(container.querySelector(`.${styles.interruptedBanner}`)).toHaveClass(styles[`tone_${runTone("interrupted")}`]);
  });

  it("opens the tab the URL names", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage("/pipelines/payments/checkout-api%2Fmain/run-1?tab=tests");
    await screen.findByText(/Build #42/);
    expect(screen.getByRole("tab", { name: /Tests/ })).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("tab", { name: /Log/ })).toHaveAttribute("aria-selected", "false");
  });

  it("writes the selected tab to the URL", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderWithProbe("/pipelines/payments/checkout-api%2Fmain/run-1");
    await screen.findByText(/Build #42/);
    fireEvent.click(screen.getByRole("tab", { name: /Artifacts/ }));
    expect(screen.getByTestId("location")).toHaveTextContent("?tab=artifacts");
    expect(screen.getByRole("tab", { name: /Artifacts/ })).toHaveAttribute("aria-selected", "true");
  });

  it("falls back to the Log tab and drops an unknown tab value", async () => {
    mockNavigate.mockImplementationOnce((to, options) => realNavigate.current(to, options));
    mockGetRun.mockResolvedValue(baseRun());
    renderWithProbe("/pipelines/payments/checkout-api%2Fmain/run-1?tab=bogus");
    await screen.findByText(/Build #42/);
    expect(screen.getByRole("tab", { name: /Log/ })).toHaveAttribute("aria-selected", "true");
    await waitFor(() => expect(screen.getByTestId("location")).toHaveTextContent(/^$/));
  });

  it("shows the trail on a refused trigger card", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({
        result: "TRIGGER_FAILED",
        buildNumber: undefined,
        durationMs: undefined,
        startedAt: undefined,
        triggerReasonCode: "JOB_NOT_FOUND",
      }),
    );
    renderPage();
    await screen.findByText("The job does not exist on the controller.");
    const trail = screen.getByRole("navigation", { name: "Job path" });
    expect(within(trail).getByText("Not started")).toHaveAttribute("aria-current", "page");
    expect(document.title).toMatch(/^Not started · /);
  });
});

describe("BuildPage — the header's source facts", () => {
  it("renders the branch, the short commit, and the record's own cause on the meta line", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({ branch: "main", scmRevision: "abcdef1234567890", cause: "Push" }),
    );
    renderPage();
    await screen.findByText(/Build #42/);

    // The trail also names the job "main", so the branch is read from the meta line.
    const meta = screen.getByText("abcdef12").closest("div")!;
    expect(within(meta).getByText("main")).toBeInTheDocument();
    expect(within(meta).getByText("abcdef12")).toBeInTheDocument();
    // The heading carries no cause, so the cause string appears on the meta line alone.
    expect(within(meta).getByText("Push")).toBeInTheDocument();
    expect(screen.queryByText("abcdef1234567890")).not.toBeInTheDocument();
  });

  it("renders the definition path, the libraries, and the pod templates in the Ran with row", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({
        source: {
          definitionPath: "ci/Jenkinsfile",
          libraries: [{ name: "acme", version: "1.2.3", revision: "abcdef1234567890" }],
          podTemplates: [{ name: "maven", label: "maven", image: "maven:3.9.6" }],
        },
      }),
    );
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.getByText("Ran with")).toBeInTheDocument();
    expect(screen.getByText("ci/Jenkinsfile")).toBeInTheDocument();
    expect(screen.getByText("acme@1.2.3 abcdef12")).toBeInTheDocument();
    expect(screen.getByText("maven (maven:3.9.6)")).toBeInTheDocument();
  });

  it("renders the row's values alone when the record carries no version and no revision", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({ source: { libraries: [{ name: "acme" }], podTemplates: [{ name: "maven" }] } }),
    );
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.getByText("Ran with")).toBeInTheDocument();
    expect(screen.getByText("acme")).toBeInTheDocument();
    expect(screen.getByText("maven")).toBeInTheDocument();
  });

  it("renders no Ran with row for a record with no source object", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.queryByText("Ran with")).not.toBeInTheDocument();
  });

  it("renders no Ran with row for an empty source object", async () => {
    mockGetRun.mockResolvedValue(baseRun({ source: {} }));
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.queryByText("Ran with")).not.toBeInTheDocument();
  });
});

describe("BuildPage — live run events", () => {
  /** notification builds one frame of the tenant run stream. */
  function notification(overrides: Record<string, unknown> = {}) {
    return {
      kind: "run",
      cluster: "core",
      tenant: "payments",
      job_path: "checkout-api/main",
      run_id: "run-1",
      seq: 1,
      at: "2026-01-01T00:00:00Z",
      ...overrides,
    };
  }

  it("refetches the record for a matching run event", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage();
    await screen.findByText(/Build #42/);
    const before = mockGetRun.mock.calls.length;

    await runFrames({ type: "run", data: notification() });

    expect(mockGetRun.mock.calls.length).toBeGreaterThan(before);
  });

  it("refetches the record for a matching stage event, and renders the stage the record carries", async () => {
    mockGetRun.mockResolvedValueOnce(baseRun({ status: "RUNNING", result: undefined, stages: [] }));
    renderPage();
    await screen.findByText(/Build #42/);
    expect(stageNode("Deploy")).toBeNull();

    mockGetRun.mockResolvedValue(
      baseRun({
        status: "RUNNING",
        result: undefined,
        stages: [{ stageId: "s1", name: "Deploy", status: "IN_PROGRESS" }],
      }),
    );
    await runFrames({ type: "stage", data: notification({ kind: "stage" }) });

    await waitFor(() => expect(stageNode("Deploy")).toBeInTheDocument());
  });

  it("refetches the record for a lock event of this run, which the notifier can send in place of a stage event", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage();
    await screen.findByText(/Build #42/);
    const before = mockGetRun.mock.calls.length;

    await runFrames({ type: "lock", data: notification({ kind: "lock", lock_name: "payments/deploy", state: "HELD" }) });

    expect(mockGetRun.mock.calls.length).toBeGreaterThan(before);
  });

  it("refetches the record on a wait frame for its own run", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage();
    await screen.findByText(/Build #42/);
    const before = mockGetRun.mock.calls.length;

    await runFrames({ type: "wait", data: notification({ kind: "wait", state: "waiting" }) });

    expect(mockGetRun.mock.calls.length).toBeGreaterThan(before);
  });

  it("refetches nothing for an event of another run", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage();
    await screen.findByText(/Build #42/);
    const before = mockGetRun.mock.calls.length;

    await runFrames({ type: "run", data: notification({ run_id: "run-9" }) });
    await act(async () => {
      await Promise.resolve();
    });

    expect(mockGetRun.mock.calls.length).toBe(before);
  });

  it("refetches the record for a frame of its run that a frame of another run follows in one burst", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage();
    await screen.findByText(/Build #42/);
    const before = mockGetRun.mock.calls.length;

    await runFrames(
      { type: "run", data: notification() },
      { type: "run", data: notification({ run_id: "run-9" }) },
    );

    expect(mockGetRun.mock.calls.length).toBeGreaterThan(before);
  });

  it("refetches the record once for a burst of several frames of its run", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage();
    await screen.findByText(/Build #42/);
    const before = mockGetRun.mock.calls.length;

    await runFrames(
      { type: "run", data: notification() },
      { type: "stage", data: notification({ kind: "stage" }) },
      { type: "wait", data: notification({ kind: "wait", state: "waiting" }) },
    );
    await act(async () => {
      await Promise.resolve();
    });

    expect(mockGetRun.mock.calls.length).toBe(before + 1);
  });

  it("polls the record while the stream is not open and the run is not terminal", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      mockGetRun.mockResolvedValue(baseRun({ status: "RUNNING", result: undefined }));
      tenantStreamReady("closed");
      renderPage();
      await screen.findByText(/Build #42/);
      const before = mockGetRun.mock.calls.length;

      await act(async () => {
        await vi.advanceTimersByTimeAsync(6_000);
      });

      expect(mockGetRun.mock.calls.length).toBeGreaterThanOrEqual(before + 2);
    } finally {
      vi.useRealTimers();
    }
  });

  it("runs no poll while the stream is open", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      mockGetRun.mockResolvedValue(baseRun({ status: "RUNNING", result: undefined }));
      tenantStreamReady("open");
      renderPage();
      await screen.findByText(/Build #42/);
      const settled = mockGetRun.mock.calls.length;

      await act(async () => {
        await vi.advanceTimersByTimeAsync(9_000);
      });

      expect(mockGetRun.mock.calls.length).toBe(settled);
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("BuildPage — run summary and failure digest", () => {
  it("renders the summary row when the record carries a summary", async () => {
    mockGetRun.mockResolvedValue(baseRun({ summary: "flaky on the first attempt" }));
    renderPage();

    expect(await screen.findByText("flaky on the first attempt")).toBeInTheDocument();
    expect(screen.getByText("Summary")).toBeInTheDocument();
  });

  it("renders no summary row when the record carries no summary", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.queryByText("Summary")).toBeNull();
    expect(screen.queryByText("Dismissed")).toBeNull();
  });

  it("renders the dismissed line when the record carries a dismissal", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({ result: "FAILURE", dismissal: { actor: "alice", at: "2026-12-01T09:00:00Z" } }),
    );
    renderPage();

    expect(await screen.findByText(/alice dismissed this failure from Needs attention/)).toBeInTheDocument();
    expect(screen.getByText("Dismissed")).toBeInTheDocument();
  });

  it("renders every part of a full digest", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({
        result: "FAILURE",
        digest: {
          stage: "Integration Test",
          error: "three tests failed",
          failedTests: { failed: 2, skipped: 1, total: 10 },
          logTail: "Traceback\n  at job.groovy:12",
        },
      }),
    );
    renderPage();

    expect(await screen.findByText("Integration Test")).toBeInTheDocument();
    expect(screen.getByText(/: three tests failed/)).toBeInTheDocument();
    expect(screen.getByText("2 failed, 1 skipped of 10")).toBeInTheDocument();
    expect(screen.getByText(/at job\.groovy:12/).tagName).toBe("PRE");
  });

  it("names the digest's failed cases beside the counts, each linked to its history", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({
        result: "FAILURE",
        digest: {
          failedTests: {
            failed: 2,
            total: 10,
            cases: [
              { suite: "unit", className: "com.example.FooTest", name: "bar", caseKey: "com.example.FooTest/bar" },
              { suite: "unit", className: "com.example.FooTest", name: "baz", caseKey: "com.example.FooTest/baz" },
            ],
          },
        },
      }),
    );
    renderPage();

    expect(await screen.findByText("2 failed of 10")).toBeInTheDocument();
    const list = screen.getByRole("list", { name: "Failed test cases" });
    const links = within(list).getAllByRole("link");
    expect(links.map((l) => l.textContent)).toEqual(["com.example.FooTest › bar", "com.example.FooTest › baz"]);
    expect(links[0]).toHaveAttribute("href", "/pipelines/payments/checkout-api%2Fmain/tests/com.example.FooTest%2Fbar");
  });

  it("shows the counts alone when the digest names no case", async () => {
    mockGetRun.mockResolvedValue(baseRun({ result: "FAILURE", digest: { failedTests: { failed: 3 } } }));
    renderPage();

    expect(await screen.findByText("3 failed")).toBeInTheDocument();
    expect(screen.queryByRole("list", { name: "Failed test cases" })).toBeNull();
  });

  it("renders the digest card for a log tail alone, with no stage line and no counts", async () => {
    mockGetRun.mockResolvedValue(baseRun({ digest: { logTail: "boom" } }));
    renderPage();

    expect(await screen.findByText("Digest")).toBeInTheDocument();
    const tail = screen.getByText("boom");
    expect(tail.tagName).toBe("PRE");
    // The card body holds the tail alone: no stage line and no test counts.
    expect(tail.parentElement?.textContent).toBe("boom");
    expect(screen.queryByText(/\bfailed\b/)).toBeNull();
    expect(screen.queryByText(/skipped/)).toBeNull();
  });

  it("renders no digest card when the record carries no digest", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.queryByText("Digest")).toBeNull();
  });

  it("renders a lone failed count with no skipped count and no total", async () => {
    mockGetRun.mockResolvedValue(baseRun({ result: "FAILURE", digest: { failedTests: { failed: 1 } } }));
    renderPage();

    expect(await screen.findByText("1 failed")).toBeInTheDocument();
    expect(screen.queryByText(/skipped/)).toBeNull();
    expect(screen.queryByText(/of \d/)).toBeNull();
  });

  it("shows the interrupted banner, then the digest card, then the log tab", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({ result: "INTERRUPTED", interruptedReason: "node lost", digest: { stage: "Deploy" } }),
    );
    renderPage();

    const banner = await screen.findByRole("alert");
    const digestTitle = screen.getByText("Digest");
    const stages = screen.getByRole("navigation", { name: "Stages" });

    expect(banner.compareDocumentPosition(digestTitle)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    expect(digestTitle.compareDocumentPosition(stages)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
  });
});

describe("BuildPage — the digest link to the first error line", () => {
  const LINK = /First error in the log/;
  const failedRun = () => baseRun({ result: "FAILURE", digest: { stage: "Test", logTail: "tail" } });
  const meta = (firstErrorLine?: number) => ({
    type: "meta",
    data: { runId: "run-1", chunkCount: 1, byteCount: 10, droppedBytes: 0, complete: true, status: "COMPLETED", firstErrorLine },
  });
  const line = (n: number) => ({ type: "line", data: { n, off: n * 10, ts: 1700000000000, text: `row ${n}` } });

  // JSDOM has no layout. The stub puts the viewer below the fold, so each
  // resolved jump calls scrollIntoView one time.
  const scrollIntoView = vi.fn();
  const originalScroll = HTMLElement.prototype.scrollIntoView;
  const originalRect = HTMLElement.prototype.getBoundingClientRect;
  beforeEach(() => {
    HTMLElement.prototype.scrollIntoView = scrollIntoView;
    HTMLElement.prototype.getBoundingClientRect = () => ({ top: 900, bottom: 1300, height: 400, width: 0 }) as DOMRect;
  });
  afterEach(() => {
    HTMLElement.prototype.scrollIntoView = originalScroll;
    HTMLElement.prototype.getBoundingClientRect = originalRect;
  });

  it("shows no link until the line is known, then links to the line address", async () => {
    mockGetRun.mockResolvedValue(failedRun());
    renderPage("/pipelines/payments/checkout-api%2Fmain/run-1?tab=tests&x=1");
    await screen.findByText("Digest");
    expect(screen.queryByRole("link", { name: LINK })).toBeNull();

    act(() => logFrame(meta(3)));
    const link = screen.getByRole("link", { name: "First error in the log · line 3" });
    expect(link).toHaveAttribute("href", "/pipelines/payments/checkout-api%2Fmain/run-1?tab=log&x=1#L3");
  });

  it("shows no link when the log has no first error line", async () => {
    mockGetRun.mockResolvedValue(failedRun());
    renderPage();
    await screen.findByText("Digest");
    act(() => logFrame(meta()));
    expect(screen.queryByRole("link", { name: LINK })).toBeNull();
  });

  it("shows no link for a result that has no first-error control", async () => {
    mockGetRun.mockResolvedValue(baseRun({ result: "NOT_BUILT", digest: { logTail: "tail" } }));
    renderPage();
    await screen.findByText("Digest");
    act(() => logFrame(meta(3)));
    expect(screen.queryByRole("link", { name: LINK })).toBeNull();
  });

  it("takes the value of the end frame over the meta value", async () => {
    mockGetRun.mockResolvedValue(failedRun());
    renderPage();
    await screen.findByText("Digest");
    act(() => logFrame(meta(3)));
    act(() => logFrame({ type: "end", data: { result: "FAILURE", logComplete: true, firstErrorLine: 7 } }));
    expect(screen.getByRole("link", { name: LINK })).toHaveTextContent("line 7");
  });

  it("opens the Log tab from another tab and jumps to the line", async () => {
    mockGetRun.mockResolvedValue(failedRun());
    renderPage("/pipelines/payments/checkout-api%2Fmain/run-1?tab=tests");
    await screen.findByText("Digest");
    act(() => [meta(3), line(1), line(2), line(3)].forEach(logFrame));
    expect(scrollIntoView).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole("link", { name: LINK }));
    expect(screen.getByRole("tab", { name: "Log" })).toHaveAttribute("aria-selected", "true");
    await waitFor(() => expect(scrollIntoView).toHaveBeenCalledTimes(1));
  });

  it("jumps on each selection while the Log tab is open", async () => {
    mockGetRun.mockResolvedValue(failedRun());
    renderPage();
    await screen.findByText("Digest");
    act(() => [meta(3), line(1), line(2)].forEach(logFrame));

    // The row of line 3 does not exist yet, so the jump waits for it.
    fireEvent.click(screen.getByRole("link", { name: LINK }));
    expect(scrollIntoView).not.toHaveBeenCalled();
    act(() => logFrame(line(3)));
    await waitFor(() => expect(scrollIntoView).toHaveBeenCalledTimes(1));

    fireEvent.click(screen.getByRole("link", { name: LINK }));
    await waitFor(() => expect(scrollIntoView).toHaveBeenCalledTimes(2));
  });

  it("keeps the record of a run that this session requested", async () => {
    mockGetRun.mockResolvedValue(failedRun());
    renderPage({ pathname: "/pipelines/payments/checkout-api%2Fmain/run-1", state: { requested: true } });
    await screen.findByText("Digest");
    act(() => logFrame(meta(3)));
    const reads = mockGetRun.mock.calls.length;

    fireEvent.click(screen.getByRole("link", { name: LINK }));
    expect(screen.getByText("Digest")).toBeInTheDocument();
    expect(mockGetRun).toHaveBeenCalledTimes(reads);
  });
});

describe("BuildPage — pending inputs", () => {
  /** pendingInput builds one input step on top of baseRun's run. */
  function pendingInput(overrides: Partial<RunInput> = {}): RunInput {
    return {
      id: "in-1",
      message: "Approve the release?",
      ok: "Ship it",
      parameters: [
        {
          name: "ENV",
          type: "ChoiceParameterDefinition",
          defaultValue: "prod",
          choices: ["prod", "staging"],
        },
      ],
      ...overrides,
    };
  }

  /** grantTenantPipelinesRead makes usePermissions report a payments read
   * grant and no write grant. */
  function grantTenantPipelinesRead() {
    vi.mocked(usePermissions).mockReturnValue({
      data: {
        global: {},
        scopes: [],
        tenants: [{ tenant: "payments", jobs: [], capabilities: { pipelines: { read: true } } }],
      },
    } as unknown as ReturnType<typeof usePermissions>);
  }

  /** notification builds one frame of the tenant run stream. */
  function notification(overrides: Record<string, unknown> = {}) {
    return {
      kind: "run",
      cluster: "core",
      tenant: "payments",
      job_path: "checkout-api/main",
      run_id: "run-1",
      seq: 1,
      at: "2026-01-01T00:00:00Z",
      ...overrides,
    };
  }

  /** flush settles the request the page started. */
  async function flush() {
    await act(async () => {
      await Promise.resolve();
    });
  }

  it("renders the pending input card under the digest card and above the log tab", async () => {
    mockGetRun.mockResolvedValue(baseRun({ digest: { stage: "Deploy" }, inputs: [pendingInput()] }));
    renderPage();

    const digestTitle = await screen.findByText("Digest");
    const inputTitle = screen.getByText("Pending input");
    const stages = screen.getByRole("navigation", { name: "Stages" });

    expect(digestTitle.compareDocumentPosition(inputTitle)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    expect(inputTitle.compareDocumentPosition(stages)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
  });

  it("shows Waiting for input in the header pill while the run waits for an answer", async () => {
    mockGetRun.mockResolvedValue(baseRun({ status: "RUNNING", result: undefined, inputs: [pendingInput()] }));
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.getByText("Waiting for input")).toBeInTheDocument();
  });

  it("renders the message, the parameter control, the step's own proceed label, and the abort control", async () => {
    mockGetRun.mockResolvedValue(baseRun({ inputs: [pendingInput()] }));
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.getByText("Approve the release?")).toBeInTheDocument();
    expect(screen.getByLabelText("ENV")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Ship it" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Abort" })).toBeInTheDocument();
  });

  it("renders a fallback message for an input that declares none", async () => {
    mockGetRun.mockResolvedValue(baseRun({ inputs: [pendingInput({ message: undefined })] }));
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.getByText("This build waits for an answer.")).toBeInTheDocument();
  });

  it("renders a declared choice list as a select that starts at the declared default", async () => {
    mockGetRun.mockResolvedValue(baseRun({ inputs: [pendingInput()] }));
    renderPage();
    await screen.findByText(/Build #42/);

    const control = screen.getByLabelText("ENV") as HTMLSelectElement;
    expect(control.tagName).toBe("SELECT");
    expect(control.value).toBe("prod");
    expect(screen.getByRole("option", { name: "staging" })).toBeInTheDocument();
  });

  it("renders a file parameter as a disabled control with an explanation", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({
        inputs: [pendingInput({ parameters: [{ name: "BUNDLE", type: "FileParameterDefinition" }] })],
      }),
    );
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.getByLabelText("BUNDLE")).toBeDisabled();
    expect(
      screen.getByText("A file parameter cannot be set from this page. The step uses its own value."),
    ).toBeInTheDocument();
  });

  it("renders no form for an input that declares no parameter, and sends an empty body", async () => {
    mockProceedRunInput.mockResolvedValue({ state: "requested" });
    mockGetRun.mockResolvedValue(baseRun({ inputs: [pendingInput({ parameters: [] })] }));
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.queryByLabelText("ENV")).toBeNull();
    // The empty list renders no control at all.
    const card = screen.getByText("Pending input").parentElement?.parentElement;
    expect(card!.querySelectorAll("input, select, textarea")).toHaveLength(0);

    fireEvent.click(screen.getByRole("button", { name: "Ship it" }));
    await flush();

    expect(mockProceedRunInput).toHaveBeenCalledWith("run-1", "in-1", {});
  });

  it("labels the proceed control Proceed when the step declares no label", async () => {
    mockGetRun.mockResolvedValue(baseRun({ inputs: [pendingInput({ ok: undefined })] }));
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.getByRole("button", { name: "Proceed" })).toBeInTheDocument();
  });

  it("names the declared submitter and renders no control for the submitter parameter", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({
        inputs: [pendingInput({ submitter: "payments/release-managers", submitterParameter: "APPROVER" })],
      }),
    );
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.getByText("Only payments/release-managers may answer this input.")).toBeInTheDocument();
    expect(screen.queryByLabelText("APPROVER")).toBeNull();
  });

  it("renders a read-only caller the card, no answer control, and every control disabled", async () => {
    grantTenantPipelinesRead();
    mockGetRun.mockResolvedValue(baseRun({ inputs: [pendingInput()] }));
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.getByText("Approve the release?")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Ship it" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Abort" })).toBeNull();
    expect(screen.getByLabelText("ENV")).toBeDisabled();
  });

  it("refetches the record for an input frame of this run, which the page subscribes to", async () => {
    mockGetRun.mockResolvedValue(baseRun({ inputs: [pendingInput()] }));
    renderPage();
    await screen.findByText(/Build #42/);
    const before = mockGetRun.mock.calls.length;

    await runFrames({ type: "input", data: notification({ kind: "input" }) });

    expect(mockGetRun.mock.calls.length).toBeGreaterThan(before);
    const tenantStream = mockUseEventStream.mock.calls.find((call) => call[1] === "pipelines:payments");
    expect(tenantStream?.[2]).toContain("input");
  });

  it("sends no value for an untouched control, so the plugin applies the declared default", async () => {
    mockProceedRunInput.mockResolvedValue({ state: "requested" });
    mockGetRun.mockResolvedValue(baseRun({ inputs: [pendingInput()] }));
    renderPage();
    await screen.findByText(/Build #42/);

    fireEvent.click(screen.getByRole("button", { name: "Ship it" }));
    await flush();

    expect(mockProceedRunInput).toHaveBeenCalledWith("run-1", "in-1", {});
  });

  it("shows the requested toast, refetches the record, sends the edited body, and keeps the entry", async () => {
    mockProceedRunInput.mockResolvedValue({ state: "requested" });
    mockGetRun.mockResolvedValue(baseRun({ inputs: [pendingInput()] }));
    renderPage();
    await screen.findByText(/Build #42/);
    const before = mockGetRun.mock.calls.length;

    fireEvent.change(screen.getByLabelText("ENV"), { target: { value: "staging" } });
    fireEvent.click(screen.getByRole("button", { name: "Ship it" }));
    await flush();

    expect(mockProceedRunInput).toHaveBeenCalledWith("run-1", "in-1", { ENV: "staging" });
    expect(mockToast).toHaveBeenCalledWith("Proceed requested");
    expect(mockGetRun.mock.calls.length).toBeGreaterThan(before);
    // The record still carries the input, so the entry stands.
    expect(screen.getByText("Approve the release?")).toBeInTheDocument();
  });

  it("shows the abort requested toast for the abort control", async () => {
    mockAbortRunInput.mockResolvedValue({ state: "requested" });
    mockGetRun.mockResolvedValue(baseRun({ inputs: [pendingInput()] }));
    renderPage();
    await screen.findByText(/Build #42/);

    fireEvent.click(screen.getByRole("button", { name: "Abort" }));
    await flush();

    expect(mockAbortRunInput).toHaveBeenCalledWith("run-1", "in-1");
    expect(mockToast).toHaveBeenCalledWith("Abort requested");
  });

  it("disables the controls of the entry while a request is in flight", async () => {
    mockProceedRunInput.mockReturnValue(new Promise(() => {}));
    mockGetRun.mockResolvedValue(baseRun({ inputs: [pendingInput()] }));
    renderPage();
    await screen.findByText(/Build #42/);

    fireEvent.click(screen.getByRole("button", { name: "Ship it" }));
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0));
    });

    expect(mockProceedRunInput).toHaveBeenCalledTimes(1);
    // The pending request disables the whole entry: both answer controls and
    // the parameter control.
    const proceed = screen.getByRole("button", { name: "Ship it" });
    expect(proceed.outerHTML).toContain("disabled");
    expect(screen.getByRole("button", { name: "Abort" }).outerHTML).toContain("disabled");
    expect(screen.getByLabelText("ENV")).toBeDisabled();
  });

  it("renders no pending input card for a run that holds no input", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.queryByText("Pending input")).toBeNull();
  });
});

describe("BuildPage — restart from stage", () => {
  it("shows the Restart from stage control for a finished run that restarts", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    mockGetRunRestart.mockResolvedValue({ restartable: true, stages: ["build", "deploy"] });
    renderPage();

    expect(await screen.findByRole("button", { name: /Restart from stage/ })).toBeInTheDocument();
    expect(mockGetRunRestart).toHaveBeenCalledWith("run-1");
  });

  it("shows no Restart from stage control for a run that does not restart", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    mockGetRunRestart.mockResolvedValue({ restartable: false, stages: [], reason: "not-declarative" });
    renderPage();
    await screen.findByText(/Build #42/);
    await waitFor(() => expect(mockGetRunRestart).toHaveBeenCalled());

    expect(screen.queryByRole("button", { name: /Restart from stage/ })).toBeNull();
  });

  it("reads no restart answer without the write grant", async () => {
    vi.mocked(usePermissions).mockReturnValue({
      data: {
        global: {},
        scopes: [],
        tenants: [{ tenant: "payments", jobs: [], capabilities: { pipelines: { read: true } } }],
      },
    } as unknown as ReturnType<typeof usePermissions>);
    mockGetRun.mockResolvedValue(baseRun());
    mockGetRunRestart.mockResolvedValue({ restartable: true, stages: ["build"] });
    renderPage();
    await screen.findByText(/Build #42/);

    expect(mockGetRunRestart).not.toHaveBeenCalled();
    expect(screen.queryByRole("button", { name: /Restart from stage/ })).toBeNull();
  });
});

describe("BuildPage — replay", () => {
  function scriptRead(overrides: Partial<RunScript> = {}): RunScript {
    return {
      script: "pipeline { agent any }",
      loadedScripts: {},
      definitionKind: "script",
      replayable: true,
      reason: "",
      ...overrides,
    };
  }

  function grantTenantPipelinesRead() {
    vi.mocked(usePermissions).mockReturnValue({
      data: {
        global: {},
        scopes: [],
        tenants: [{ tenant: "payments", jobs: [], capabilities: { pipelines: { read: true } } }],
      },
    } as unknown as ReturnType<typeof usePermissions>);
  }

  it("shows the Replay control for a finished run that replays", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    mockGetRunScript.mockResolvedValue(scriptRead());
    renderPage();

    expect(await screen.findByRole("button", { name: /Replay/ })).toBeInTheDocument();
    expect(mockGetRunScript).toHaveBeenCalledWith("run-1");
    expect(screen.getByRole("button", { name: /Re-run/ })).toBeInTheDocument();
  });

  it("shows no Replay control and reads no script without the write grant", async () => {
    grantTenantPipelinesRead();
    mockGetRun.mockResolvedValue(baseRun());
    mockGetRunScript.mockResolvedValue(scriptRead());
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.queryByRole("button", { name: /Replay/ })).toBeNull();
    expect(mockGetRunScript).not.toHaveBeenCalled();
  });

  it("shows no Replay control and no reason for a run that does not replay", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    mockGetRunScript.mockResolvedValue(scriptRead({ script: "", replayable: false, reason: "The run used a masked parameter." }));
    renderPage();
    await screen.findByText(/Build #42/);
    await waitFor(() => expect(mockGetRunScript).toHaveBeenCalled());

    expect(screen.queryByRole("button", { name: /Replay/ })).toBeNull();
    expect(screen.queryByText("The run used a masked parameter.")).toBeNull();
  });

  it("reads no script for a run that has not ended", async () => {
    mockGetRun.mockResolvedValue(baseRun({ status: "RUNNING", result: undefined }));
    renderPage();
    await screen.findByText(/Build #42/);

    expect(mockGetRunScript).not.toHaveBeenCalled();
    expect(screen.queryByRole("button", { name: /Replay/ })).toBeNull();
  });

  it("submits the edited script and opens the new run in the requested state", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    mockGetRunScript.mockResolvedValue(scriptRead());
    mockReplayRun.mockResolvedValue({ runId: "run-9", intentKey: "replay:run-1:run-9", state: "requested" });
    editorText = "pipeline { agent none }";
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: /Replay/ }));
    const drawer = screen.getByRole("dialog", { name: "Replay this build" });
    fireEvent.click(within(drawer).getByRole("button", { name: "Replay" }));

    await waitFor(() =>
      expect(mockNavigate).toHaveBeenCalledWith("/pipelines/payments/checkout-api%2Fmain/run-9", {
        state: { requested: true },
      }),
    );
    expect(mockReplayRun).toHaveBeenCalledWith("run-1", "pipeline { agent none }");
    expect(mockToast).not.toHaveBeenCalled();
    expect(screen.queryByRole("dialog", { name: "Replay this build" })).toBeNull();
  });

  it("closes the drawer without a request", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    mockGetRunScript.mockResolvedValue(scriptRead());
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: /Replay/ }));
    fireEvent.click(screen.getByRole("button", { name: "Close" }));

    expect(screen.queryByRole("dialog", { name: "Replay this build" })).toBeNull();
    expect(mockReplayRun).not.toHaveBeenCalled();
  });
});

describe("BuildPage — refused command notice", () => {
  it("shows the newest refused cancel with its status, actor, and error", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({
        commandRefusal: {
          command: "cancel",
          actor: "alice",
          httpStatus: 404,
          error: "Not Found: no build carries run id run-1",
          refusedAt: "2026-09-29T12:03:00Z",
        },
      }),
    );
    renderPage();
    await screen.findByText(/Build #42/);
    const notice = screen.getByText(
      /^Cancel refused \(HTTP 404\) by alice at .*: Not Found: no build carries run id run-1$/,
    );
    expect(notice).toHaveAttribute("role", "status");
  });

  it("shows no notice when the run holds no refusal", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage();
    await screen.findByText(/Build #42/);
    expect(screen.queryByText(/refused/)).not.toBeInTheDocument();
  });
});

describe("BuildPage — a refused script signature", () => {
  it("names the refused signature in the banner", async () => {
    mockGetRun.mockResolvedValue(baseRun({ result: "FAILURE", rejectedSignature: "method hudson.Util getHost" }));
    renderPage();
    await screen.findByText(/Build #42/);
    const text = screen.getByText(/The script sandbox refused/);
    expect(text).toHaveTextContent(
      "The script sandbox refused method hudson.Util getHost. An operator approves a signature on the cell pool.",
    );
    expect(screen.getByText("method hudson.Util getHost").tagName).toBe("CODE");
  });

  it("shows no refused-signature banner when the run carries none", async () => {
    mockGetRun.mockResolvedValue(baseRun({ result: "FAILURE" }));
    renderPage();
    await screen.findByText(/Build #42/);
    expect(screen.queryByText(/The script sandbox refused/)).not.toBeInTheDocument();
  });
});

describe("BuildPage — concurrency wait", () => {
  it("shows the waiting notice for a capped run", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({
        status: "QUEUED",
        result: undefined,
        buildNumber: undefined,
        waiting: { kind: "tenant", limit: "deploys", max: 1, running: 1, since: "2026-10-12T01:00:00Z" },
      }),
    );
    renderPage();
    expect(
      await screen.findByText("Waiting on concurrency limit deploys: 1 of 1 build running."),
    ).toBeInTheDocument();
  });

  it("shows the cell cap notice", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({
        status: "QUEUED",
        result: undefined,
        buildNumber: undefined,
        waiting: { kind: "cell", cell: "cell-a", max: 3, running: 2, since: "2026-10-12T01:00:00Z" },
      }),
    );
    renderPage();
    expect(
      await screen.findByText("Waiting on the tenant cap of cell cell-a: 2 of 3 builds running."),
    ).toBeInTheDocument();
  });
});

describe("BuildPage — a duplicate run", () => {
  it("names the state Duplicate with its note, in the pill and the title, and offers Re-run but no Cancel", async () => {
    mockGetRun.mockResolvedValue(
      baseRun({ status: "DUPLICATE", result: undefined, buildNumber: undefined, startedAt: undefined, durationMs: undefined }),
    );
    renderPage();
    await screen.findByText(/Build #\?/);

    expect(screen.getByText("Duplicate")).toBeInTheDocument();
    expect(screen.queryByText("Queued")).not.toBeInTheDocument();
    expect(screen.getByText(DUPLICATE_RUN_NOTE)).toBeInTheDocument();
    await waitFor(() => expect(document.title).toBe("Duplicate · checkout-api/main · payments"));
    expect(screen.queryByRole("button", { name: /Cancel/ })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /Re-run/ })).toBeEnabled();
  });

  it("keeps the Duplicate state for a duplicate run that stores a result", async () => {
    mockGetRun.mockResolvedValue(baseRun({ status: "DUPLICATE", result: "ABORTED" }));
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.getByText("Duplicate")).toBeInTheDocument();
    expect(screen.queryByText("Aborted")).not.toBeInTheDocument();
  });

  it("shows no duplicate note for a completed run", async () => {
    mockGetRun.mockResolvedValue(baseRun());
    renderPage();
    await screen.findByText(/Build #42/);

    expect(screen.queryByText(DUPLICATE_RUN_NOTE)).not.toBeInTheDocument();
  });

  it("runs no poll for a duplicate run while the stream is closed", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      mockGetRun.mockResolvedValue(baseRun({ status: "DUPLICATE", result: undefined }));
      tenantStreamReady("closed");
      renderPage();
      await screen.findByText(/Build #42/);
      const settled = mockGetRun.mock.calls.length;

      await act(async () => {
        await vi.advanceTimersByTimeAsync(9_000);
      });

      expect(mockGetRun.mock.calls.length).toBe(settled);
    } finally {
      vi.useRealTimers();
    }
  });
});

const STAGES = [
  { stageId: "7", name: "Build", status: "SUCCESS", startedAt: "2026-01-01T00:00:00Z", durationMs: 4000 },
  { stageId: "12", name: "Unit tests", status: "SUCCESS", startedAt: "2026-01-01T00:00:04Z", durationMs: 4000 },
  { stageId: "14", name: "Test", status: "FAILURE", startedAt: "2026-01-01T00:00:08Z", durationMs: 8000 },
];
const logLine = (n: number, stageId: string) => ({
  type: "line",
  data: { n, off: n * 10, ts: 1700000000000, text: `row ${n}`, stageId },
});
const stageEvent = (s: { stageId: string; name: string; status: string }) => ({
  type: "stage",
  data: { stageId: s.stageId, name: s.name, status: s.status, startOffset: 0, startLine: 0 },
});
/** Sends one line for each stage: 7, 12, and 14. */
function sendLog() {
  act(() => {
    for (const f of [...STAGES.map(stageEvent), logLine(1, "7"), logLine(2, "12"), logLine(3, "14")]) logFrame(f);
  });
}
const stagesNav = () => within(screen.getByRole("navigation", { name: "Stages" }));
const graphSvg = () => document.querySelector('nav[aria-label="Stages"] svg[viewBox^="0 0"] a');
const marked = () =>
  Array.from(document.querySelectorAll('nav[aria-label="Stages"] [aria-current]')).map((n) => n.getAttribute("href"));
const followed = () => screen.getByRole("button", { name: "Follow" }).getAttribute("aria-pressed");

describe("BuildPage — the marked stage and the log", () => {
  it("marks the stage the viewer reports, and a click on a node marks that stage", async () => {
    mockGetRun.mockResolvedValue(baseRun({ result: "FAILURE", stages: STAGES }));
    renderPage();
    await screen.findByText(/Build #42/);
    sendLog();
    expect(marked()).toEqual(["#stage-7"]);

    fireEvent.click(screen.getByRole("link", { name: "Test: Failed, 8s" }));
    expect(marked()).toEqual(["#stage-14"]);
  });
});

describe("pipeline card", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("A wide frame shows the graph above the tabs", async () => {
    stubFrameWidth(640);
    mockGetRun.mockResolvedValue(baseRun({ stages: STAGES }));
    renderPage();
    const heading = await screen.findByRole("heading", { name: "Pipeline" });
    expect(document.querySelectorAll('nav[aria-label="Stages"] svg a')).toHaveLength(3);
    const tabs = screen.getByRole("tablist", { name: "Run output" });
    expect(heading.compareDocumentPosition(tabs)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    const panel = within(screen.getByRole("tabpanel"));
    expect(panel.getByLabelText("Console log")).toBeInTheDocument();
    expect(panel.queryByRole("list")).toBeNull();
    expect(panel.queryByRole("group", { name: "Stage in view" })).toBeNull();
  });

  it("Another tab keeps the graph", async () => {
    mockGetRun.mockResolvedValue(baseRun({ stages: STAGES }));
    renderPage();
    await screen.findByText(/Build #42/);
    fireEvent.click(screen.getByRole("tab", { name: /^Tests/ }));
    expect(screen.queryByLabelText("Console log")).toBeNull();
    expect(stagesNav().getAllByRole("link")).toHaveLength(3);
    expect(graphSvg()).not.toBeNull();
  });

  // The page reads no feature flag for the graph. A page with no
  // FeaturesProvider has each opt-in feature off.
  it("The graph shows with the feature off", async () => {
    stubFrameWidth(900);
    mockGetRun.mockResolvedValue(baseRun({ stages: STAGES }));
    renderPage();
    await screen.findByText(/Build #42/);
    expect(document.querySelectorAll('nav[aria-label="Stages"] svg a')).toHaveLength(3);
  });

  it("shows a short line for a run with no stage, and the log keeps its place", async () => {
    mockGetRun.mockResolvedValue(baseRun({ stages: [] }));
    renderPage();
    await screen.findByText(/Build #42/);
    expect(stagesNav().getByText("This run has no stages.")).toBeInTheDocument();
    expect(within(screen.getByRole("tabpanel")).getByLabelText("Console log")).toBeInTheDocument();
  });

  it("shows the stages of a record with no start time, and the short line for one with no stage", async () => {
    mockGetRun.mockResolvedValue(baseRun({ startedAt: undefined, stages: STAGES }));
    const { unmount } = renderPage();
    await screen.findByText(/Build #42/);
    expect(stagesNav().getAllByRole("link")).toHaveLength(3);
    unmount();

    mockGetRun.mockResolvedValue(baseRun({ status: "QUEUED", result: undefined, startedAt: undefined }));
    renderPage();
    await screen.findByText(/Build #42/);
    expect(stagesNav().getByText("This run has no stages.")).toBeInTheDocument();
  });

  it("keeps the mark of one run out of the next run", async () => {
    mockGetRun.mockResolvedValue(baseRun({ stages: STAGES }));
    const { repaint } = renderPage();
    await screen.findByText(/Build #42/);
    sendLog();
    fireEvent.click(stagesNav().getByRole("link", { name: /^Test/ }));
    fireEvent.click(screen.getByRole("tab", { name: /^Tests/ }));
    expect(marked()).toEqual(["#stage-14"]);

    mockGetRun.mockResolvedValue(baseRun({ runId: "run-2", buildNumber: 43, stages: STAGES }));
    mockUseParams.mockReturnValue({ tenant: "payments", job: "checkout-api/main", run: "run-2" });
    repaint();
    await screen.findByText(/Build #43/);
    expect(marked()).toEqual(["#stage-7"]);
  });
});

describe("node and log", () => {
  let scrollIntoView: ReturnType<typeof vi.fn>;
  const original = HTMLElement.prototype.scrollIntoView;
  const originalRect = HTMLElement.prototype.getBoundingClientRect;
  const originalScrollTo = HTMLElement.prototype.scrollTo;
  /** Each position that the viewer wrote to the log box. */
  let scrolledTo: number[] = [];
  /** The log holds one header and one line for each stage, and each row has 22 pixels. */
  const HEADER = { "7": 0, "12": 44, "14": 88 };

  // The viewer box lies below the window, so a jump that scrolls the page
  // calls scrollIntoView.
  beforeEach(() => {
    scrollIntoView = vi.fn();
    mockNavigate.mockImplementation((to, options) => realNavigate.current(to, options));
    scrolledTo = [];
    HTMLElement.prototype.scrollTo = function (this: HTMLElement, options?: ScrollToOptions | number) {
      if (this.getAttribute("aria-label") === "Console log" && typeof options === "object") {
        scrolledTo.push(options.top ?? 0);
      }
    } as typeof originalScrollTo;
    vi.spyOn(Element.prototype, "scrollHeight", "get").mockReturnValue(5000);
    HTMLElement.prototype.scrollIntoView = scrollIntoView as unknown as typeof original;
    HTMLElement.prototype.getBoundingClientRect = () =>
      ({ top: 900, bottom: 1300, left: 0, right: 0, width: 0, height: 400, x: 0, y: 900, toJSON() {} }) as DOMRect;
  });
  afterEach(() => {
    HTMLElement.prototype.scrollIntoView = original;
    HTMLElement.prototype.getBoundingClientRect = originalRect;
    HTMLElement.prototype.scrollTo = originalScrollTo;
    vi.restoreAllMocks();
    mockNavigate.mockReset();
    vi.unstubAllGlobals();
  });

  const PATH = "/pipelines/payments/checkout-api%2Fmain/run-1";
  const openRun = async (over: Partial<RunDetail> = {}, address: { search?: string; hash?: string; state?: unknown } = {}) => {
    mockGetRun.mockResolvedValue(baseRun({ status: "RUNNING", result: undefined, logFinalized: false, stages: STAGES, ...over }));
    renderPage({ pathname: PATH, ...address });
    await screen.findByText(/Build #42/);
  };
  const select = (name: RegExp) => fireEvent.click(stagesNav().getByRole("link", { name }));

  it("A node selection moves the log", async () => {
    stubFrameWidth(900);
    await openRun();
    sendLog();
    expect(followed()).toBe("true");
    scrolledTo = [];
    select(/^Unit tests/);
    expect(scrolledTo).toEqual([HEADER["12"]]);
    expect(marked()).toEqual(["#stage-12"]);
    expect(followed()).toBe("false");
  });

  it("A stage selection keeps the page in place", async () => {
    stubFrameWidth(900);
    await openRun();
    sendLog();
    scrolledTo = [];
    select(/^Unit tests/);
    fireEvent.click(screen.getByRole("button", { name: "Show list" }));
    select(/^Test/);
    expect(scrolledTo).toEqual([HEADER["12"], HEADER["14"]]);
    expect(marked()).toEqual(["#stage-14"]);
    expect(scrollIntoView).not.toHaveBeenCalled();
  });

  it("A node with no log line yet", async () => {
    await openRun();
    act(() => logFrame(logLine(1, "7")));
    select(/^Test/);
    expect(followed()).toBe("true");
    scrolledTo = [];
    act(() => {
      logFrame(stageEvent(STAGES[2]));
      logFrame(logLine(2, "14"));
    });
    // The header of stage 14 is the row below the one line that the log held.
    expect(scrolledTo).toContain(22);
    expect(followed()).toBe("false");
    expect(marked()).toEqual(["#stage-14"]);
  });

  it("A node selection from another tab", async () => {
    await openRun();
    sendLog();
    fireEvent.click(screen.getByRole("tab", { name: /^Tests/ }));
    scrolledTo = [];
    select(/^Unit tests/);
    expect(scrolledTo).toContain(HEADER["12"]);
    expect(screen.getByRole("tab", { name: "Log" })).toHaveAttribute("aria-selected", "true");
    expect(marked()).toEqual(["#stage-12"]);
    expect(followed()).toBe("false");
    expect(scrollIntoView).not.toHaveBeenCalled();
  });

  it.each([900, 400])("A fragment works in both forms (%i pixels)", async (width) => {
    stubFrameWidth(width);
    await openRun({}, { hash: "#stage-14" });
    expect(document.querySelectorAll('nav[aria-label="Stages"] svg a')).toHaveLength(width === 900 ? 3 : 0);
    expect(stagesNav().queryAllByRole("listitem")).toHaveLength(width === 900 ? 0 : 3);
    sendLog();
    expect(scrolledTo).toContain(HEADER["14"]);
    expect(marked()).toEqual(["#stage-14"]);
    expect(followed()).toBe("false");
    expect(scrollIntoView).toHaveBeenCalledTimes(1);
  });

  describe("stage in the address", () => {
    it("One stage by its address and by hand", async () => {
      await openRun({}, { hash: "#stage-14" });
      expect(scrollIntoView).not.toHaveBeenCalled();
      sendLog();
      expect(scrolledTo).toContain(HEADER["14"]);
      expect(scrollIntoView).toHaveBeenCalledTimes(1);
      scrolledTo = [];
      select(/^Test/);
      expect(scrolledTo).toEqual([HEADER["14"]]);
      expect(marked()).toEqual(["#stage-14"]);
      expect(scrollIntoView).toHaveBeenCalledTimes(1);
    });

    it("A selection from another tab with a stage in the address", async () => {
      await openRun({}, { hash: "#stage-14" });
      sendLog();
      expect(scrollIntoView).toHaveBeenCalledTimes(1);
      fireEvent.click(screen.getByRole("tab", { name: /^Tests/ }));
      expect(screen.queryByLabelText("Console log")).toBeNull();
      scrolledTo = [];
      select(/^Unit tests/);
      expect(scrolledTo).toContain(HEADER["12"]);
      expect(marked()).toEqual(["#stage-12"]);
      expect(scrollIntoView).toHaveBeenCalledTimes(1);
    });

    it("moves the log for a navigation while the viewer is mounted, and scrolls the page for the first one", async () => {
      await openRun();
      sendLog();
      // A selection with no stage in the address uses up no address.
      select(/^Unit tests/);
      scrolledTo = [];
      act(() => realNavigate.current("#stage-14"));
      expect(scrolledTo).toEqual([HEADER["14"]]);
      expect(marked()).toEqual(["#stage-14"]);
      expect(scrollIntoView).toHaveBeenCalledTimes(1);

      act(() => realNavigate.current("#stage-12"));
      expect(marked()).toEqual(["#stage-12"]);
      act(() => realNavigate.current(-1));
      expect(scrolledTo).toEqual([HEADER["14"], HEADER["12"], HEADER["14"]]);
      expect(scrollIntoView).toHaveBeenCalledTimes(1);
    });

    it("mounts the viewer again for Back, and leaves the page in place", async () => {
      await openRun({}, { hash: "#stage-14" });
      sendLog();
      fireEvent.click(screen.getByRole("tab", { name: /^Tests/ }));
      scrolledTo = [];
      act(() => realNavigate.current(-1));
      expect(scrolledTo).toContain(HEADER["14"]);
      expect(marked()).toEqual(["#stage-14"]);
      expect(scrollIntoView).toHaveBeenCalledTimes(1);
    });

    it.each(["tests", "bogus"])("opens the Log tab for an address that also names another tab (%s)", async (tab) => {
      const state = { requested: true };
      await openRun({}, { search: `?tab=${tab}`, hash: "#stage-14", state });
      expect(mockNavigate.mock.calls).toEqual([[{ search: "", hash: "#stage-14" }, { replace: true, state }]]);
      sendLog();
      expect(screen.getByRole("tab", { name: "Log" })).toHaveAttribute("aria-selected", "true");
      expect(scrolledTo).toContain(HEADER["14"]);
      expect(marked()).toEqual(["#stage-14"]);
      expect(scrollIntoView).toHaveBeenCalledTimes(1);
    });

    it("keeps the position of a person who scrolls the page before the header arrives", async () => {
      await openRun({}, { hash: "#stage-14" });
      fireEvent.scroll(window);
      sendLog();
      expect(scrolledTo).toContain(HEADER["14"]);
      expect(marked()).toEqual(["#stage-14"]);
      expect(scrollIntoView).not.toHaveBeenCalled();
    });
  });
});

describe("hidden nodes", () => {
  it("A fragment opens each enclosing heading", async () => {
    const nested = [
      ...Array.from({ length: 298 }, (_, i) => ({ stageId: String(i + 1000), name: `S${i}`, status: "SUCCESS" })),
      { stageId: "41", name: "Branch: Unit", status: "SUCCESS", parentId: "1007", nodeType: "parallel" },
      { stageId: "42", name: "Compile", status: "SUCCESS", parentId: "41" },
    ];
    mockGetRun.mockResolvedValue(baseRun({ stages: nested }));
    renderPage("/pipelines/payments/checkout-api%2Fmain/run-1#stage-42");
    await screen.findByText(/Build #42/);
    const open = Array.from(document.querySelectorAll('nav[aria-label="Stages"] button[data-key]')).map((b) => [
      b.getAttribute("data-key"),
      b.getAttribute("aria-expanded"),
    ]);
    expect(open).toEqual([
      ["bundle:1007", "true"],
      ["list:41", "true"],
    ]);
    expect(marked()).toEqual(["#stage-42"]);
  });
});

describe("log and mark", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("The toolbar in a narrow frame", async () => {
    const setWidth = stubFrameWidth(400);
    mockGetRun.mockResolvedValue(baseRun({ stages: STAGES }));
    renderPage();
    await screen.findByText(/Build #42/);
    // The style sheet pins the toolbar below the bar while this attribute is set.
    const log = screen.getByLabelText("Console log");
    expect(log.closest("[data-stage-bar]")).not.toBeNull();
    expect(screen.getByRole("group", { name: "Stage in view" })).toBeInTheDocument();
    const css = readFileSync(resolve(import.meta.dirname, "RunLogViewer.module.css"), "utf-8");
    expect(css).toMatch(/\[data-stage-bar\]\) \.toolbar \{\s*top: 128px;/);

    // A change of the form keeps the viewer mounted.
    setWidth(900);
    expect(log).toBeInTheDocument();
    expect(log.closest("[data-stage-bar]")).toBeNull();
  });
});

/** taskStages are two stages. The task runs of the tests are in the second one. */
const taskStages = [
  { stageId: "1", name: "Build", status: "SUCCESS", startedAt: "2026-01-01T00:00:00Z", durationMs: 1000 },
  { stageId: "2", name: "Review", status: "SUCCESS", startedAt: "2026-01-01T00:00:01Z", durationMs: 1000 },
];
const RUNNING: Partial<RunDetail> = { status: "RUNNING", result: undefined, durationMs: undefined, logFinalized: false };
const taskRun = (agentTasks: RunAgentTask[] | undefined, over: Partial<RunDetail> = {}) =>
  baseRun({ stages: taskStages, ...over, ...(agentTasks && { agentTasks }) });
const waitingTask = (over: Partial<RunAgentTask> = {}) => createRunTask({ state: "waiting_approval", ...over });

/** grant gives a right on each named tenant. The build is in payments, and the tasks are in tenant-a. */
function grant(rights: Record<string, "read" | "write">) {
  vi.mocked(usePermissions).mockReturnValue({
    data: {
      global: {},
      scopes: [],
      tenants: Object.entries(rights).map(([tenant, right]) => ({
        tenant, jobs: [], capabilities: { pipelines: { read: true, write: right === "write" } },
      })),
    },
  } as unknown as ReturnType<typeof usePermissions>);
}
const TASK_WRITER = { payments: "read", "tenant-a": "write" } as const;
const BUILD_WRITER = { payments: "write", "tenant-a": "read" } as const;

/** approvalsBy answers the approvals read of each task run. */
function approvalsBy(byRun: Record<string, AssistantApproval[]>) {
  mockListApprovals.mockImplementation(async ({ session }: { session: string }) => ({ items: byRun[session] ?? [] }));
}
const taskBar = () => screen.queryByRole("region", { name: /waits? for approval$/ });
const taskPanel = () => screen.queryByRole("region", { name: /^Agent tasks in/ });
const pill = () => document.querySelector(`.${styles.statusPill}`)?.textContent;
const taskEvent = (run_id: string) => ({
  type: "task",
  data: { kind: "task", tenant: "payments", job_path: "checkout-api/main", run_id, status: "RUNNING" },
});

describe("task events", () => {
  it("A task event refetches the record", async () => {
    tenantStreamReady("open");
    mockGetRun.mockResolvedValue(taskRun([createRunTask()], RUNNING));
    renderPage();
    await waitFor(() => expect(stageNode("Review")).toHaveTextContent("Running"));
    mockGetRun.mockResolvedValue(taskRun([createRunTask({ state: "completed" })], RUNNING));
    await runFrames(taskEvent("run-1"));
    await waitFor(() => expect(stageNode("Review")).toHaveTextContent("Completed"));
    expect(tenantStreamCall()[2]).toContain("task");
  });

  it("A task event of another run", async () => {
    tenantStreamReady("open");
    mockGetRun.mockResolvedValue(taskRun([createRunTask()], RUNNING));
    renderPage();
    await screen.findByText(/Build #42/);
    const reads = mockGetRun.mock.calls.length;
    await runFrames(taskEvent("run-2"));
    expect(mockGetRun).toHaveBeenCalledTimes(reads);
  });

  it("A task event after the build ended", async () => {
    tenantStreamReady("open");
    mockGetRun.mockResolvedValue(taskRun([createRunTask({ waited: false })]));
    renderPage();
    await waitFor(() => expect(stageNode("Review")).toHaveTextContent("Running"));
    mockGetRun.mockResolvedValue(taskRun([createRunTask({ waited: false, state: "failed" })]));
    await runFrames(taskEvent("run-1"));
    await waitFor(() => expect(stageNode("Review")).toHaveTextContent("Failed"));
  });

  /** heldRead makes the next read of the record wait for its answer. */
  const heldRead = () => {
    let answer!: (run: RunDetail) => void;
    let refuse!: (e: unknown) => void;
    mockGetRun.mockReturnValueOnce(new Promise<RunDetail>((res, rej) => { answer = res; refuse = rej; }));
    return { answer: (run: RunDetail) => act(async () => answer(run)), refuse: (e: unknown) => act(async () => refuse(e)) };
  };

  it("two triggers during a slow read start one more read, and the page shows its state", async () => {
    tenantStreamReady("open");
    mockGetRun.mockResolvedValue(taskRun([createRunTask()], RUNNING));
    renderPage();
    await waitFor(() => expect(stageNode("Review")).toHaveTextContent("Running"));
    const reads = mockGetRun.mock.calls.length;
    const slow = heldRead();
    await runFrames(taskEvent("run-1"));
    mockGetRun.mockResolvedValue(taskRun([createRunTask({ state: "completed" })], RUNNING));
    await runFrames(taskEvent("run-1"));
    await runFrames(taskEvent("run-1"));
    expect(mockGetRun).toHaveBeenCalledTimes(reads + 1);
    await slow.answer(taskRun([waitingTask()], RUNNING));
    await waitFor(() => expect(stageNode("Review")).toHaveTextContent("Completed"));
    expect(mockGetRun).toHaveBeenCalledTimes(reads + 2);
  });

  it("a failed read does not hide the success of the read after it", async () => {
    tenantStreamReady("open");
    mockGetRun.mockResolvedValue(taskRun([createRunTask()], RUNNING));
    renderPage();
    await waitFor(() => expect(stageNode("Review")).toHaveTextContent("Running"));
    const slow = heldRead();
    await runFrames(taskEvent("run-1"));
    mockGetRun.mockResolvedValue(taskRun([createRunTask({ state: "completed" })], RUNNING));
    await runFrames(taskEvent("run-1"));
    await slow.refuse(new ApiError(500, "broken", null));
    await waitFor(() => expect(stageNode("Review")).toHaveTextContent("Completed"));
  });

  it("a late answer of another run does not show", async () => {
    const slow = heldRead();
    mockGetRun.mockResolvedValue(taskRun([createRunTask({ state: "completed" })], { runId: "run-2" }));
    const { repaint } = renderPage();
    mockUseParams.mockReturnValue({ tenant: "payments", job: "checkout-api/main", run: "run-2" });
    repaint();
    await waitFor(() => expect(stageNode("Review")).toHaveTextContent("Completed"));
    await slow.answer(taskRun([waitingTask()], RUNNING));
    expect(stageNode("Review")).toHaveTextContent("Completed");
  });

  it("The stage record arrives after the entry", async () => {
    tenantStreamReady("open");
    const entry = createRunTask({ stageId: "19" });
    mockGetRun.mockResolvedValue(taskRun([entry], RUNNING));
    renderPage();
    expect(await screen.findByRole("region", { name: "Tasks outside a stage" })).toBeInTheDocument();
    mockGetRun.mockResolvedValue(taskRun([entry], { ...RUNNING, stages: [...taskStages, { stageId: "19", name: "Late", status: "IN_PROGRESS" }] }));
    await runFrames(taskEvent("run-1"));
    await waitFor(() => expect(stageNode("Late")).toHaveAccessibleName(/1 agent task: dependency-update Running$/));
    expect(screen.queryByRole("region", { name: "Tasks outside a stage" })).toBeNull();
  });

  describe("the poll", () => {
    beforeEach(() => void vi.useFakeTimers());
    afterEach(() => vi.useRealTimers());
    const pass = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

    it("lostNotification", async () => {
      tenantStreamReady("open");
      mockGetRun.mockResolvedValue(taskRun([createRunTask({ waited: false })]));
      const { repaint } = renderPage();
      await pass(0);
      // The open stream covers the record, so no poll runs.
      const reads = mockGetRun.mock.calls.length;
      await pass(9000);
      expect(mockGetRun).toHaveBeenCalledTimes(reads);

      tenantStreamReady("connecting");
      repaint();
      mockGetRun.mockResolvedValue(taskRun([createRunTask({ waited: false, state: "completed" })]));
      tenantStreamReady("open");
      repaint();
      await pass(0);
      expect(mockGetRun).toHaveBeenCalledTimes(reads + 1);
      expect(stageNode("Review")).toHaveTextContent("Completed");
    });

    it("lastEntryStopsThePoll", async () => {
      mockGetRun.mockResolvedValue(taskRun([createRunTask({ waited: false })]));
      renderPage();
      await pass(0);
      expect(mockGetRun).toHaveBeenCalledTimes(1);
      await pass(6000);
      expect(mockGetRun).toHaveBeenCalledTimes(3);
      mockGetRun.mockResolvedValue(taskRun([createRunTask({ waited: false, state: "completed" })]));
      await pass(3000);
      expect(mockGetRun).toHaveBeenCalledTimes(4);
      await pass(30_000);
      expect(mockGetRun).toHaveBeenCalledTimes(4);
    });

    it("a lost frame of a started task run delays its end, and the end stops the slow poll", async () => {
      const late = (state: RunAgentTask["state"]) => createRunTask({ startMode: "started", waited: false, state });
      tenantStreamReady("open");
      mockGetRun.mockResolvedValue(taskRun([late("running")]));
      renderPage();
      await pass(0);
      expect(screen.getByText("1 task run still runs")).toBeInTheDocument();
      const reads = mockGetRun.mock.calls.length;
      await pass(14_999);
      expect(mockGetRun).toHaveBeenCalledTimes(reads);

      // The read is slow, so the next intervals start no second read. One read follows it.
      const slow = heldRead();
      await pass(45_001);
      expect(mockGetRun).toHaveBeenCalledTimes(reads + 1);
      mockGetRun.mockResolvedValue(taskRun([late("completed")]));
      await slow.answer(taskRun([late("running")]));
      expect(mockGetRun).toHaveBeenCalledTimes(reads + 2);
      expect(stageNode("Review")).toHaveTextContent("Completed");
      expect(screen.queryByText("1 task run still runs")).toBeNull();
      await pass(120_000);
      expect(mockGetRun).toHaveBeenCalledTimes(reads + 2);
    });

    it("a record that is gone stops the slow poll", async () => {
      tenantStreamReady("open");
      mockGetRun.mockResolvedValue(taskRun([createRunTask({ startMode: "started", waited: false })]));
      renderPage();
      await pass(0);
      const reads = mockGetRun.mock.calls.length;
      mockGetRun.mockRejectedValue(new ApiError(404, "not found", null));
      await pass(15_000);
      expect(screen.getByText("This run no longer exists.")).toBeInTheDocument();
      await pass(120_000);
      expect(mockGetRun).toHaveBeenCalledTimes(reads + 1);
    });

    it("an ended build with no started task run that still runs starts no slow poll", async () => {
      tenantStreamReady("open");
      const started = { startMode: "started", waited: false } as const;
      for (const tasks of [undefined, [createRunTask()], [createRunTask({ ...started, state: "completed" })]]) {
        mockGetRun.mockClear();
        mockGetRun.mockResolvedValue(taskRun(tasks));
        const timers = vi.spyOn(globalThis, "setInterval");
        const { unmount } = renderPage();
        await pass(0);
        const reads = mockGetRun.mock.calls.length;
        await pass(120_000);
        expect(mockGetRun).toHaveBeenCalledTimes(reads);
        expect(timers.mock.calls.filter(([, ms]) => ms === 15_000)).toEqual([]);
        timers.mockRestore();
        unmount();
      }
    });

    it("a 404 of a stream read before the first poll answer leaves Loading, and the poll goes on", async () => {
      const first = heldRead();
      const { repaint } = renderPage();
      mockGetRun.mockRejectedValue(new ApiError(404, "not found", null));
      tenantStreamReady("open");
      repaint();
      await pass(0);
      expect(screen.getByText("Loading build...")).toBeInTheDocument();
      await first.refuse(new ApiError(404, "not found", null));
      expect(screen.getByText("This run may still be starting.")).toBeInTheDocument();
      mockGetRun.mockResolvedValue(taskRun([createRunTask()], RUNNING));
      await pass(3000);
      expect(stageNode("Review")).toHaveTextContent("Running");
    });

    it("a record that is gone after its first read stops the poll, and a frame reads it again", async () => {
      mockGetRun.mockResolvedValue(taskRun([createRunTask({ waited: false })]));
      renderPage();
      await pass(0);
      mockGetRun.mockRejectedValue(new ApiError(404, "not found", null));
      await pass(3000);
      expect(screen.getByRole("heading", { name: "Run not found" })).toBeInTheDocument();
      expect(screen.getByText("This run no longer exists.")).toBeInTheDocument();
      expect(mockGetRun).toHaveBeenCalledTimes(2);
      await pass(60_000);
      expect(mockGetRun).toHaveBeenCalledTimes(2);

      await runFrames(taskEvent("run-1"));
      expect(mockGetRun).toHaveBeenCalledTimes(3);
      expect(screen.getByText("This run no longer exists.")).toBeInTheDocument();
      mockGetRun.mockResolvedValue(taskRun([createRunTask({ waited: false })]));
      await runFrames(taskEvent("run-1"));
      expect(stageNode("Review")).toHaveTextContent("Running");
    });

    it("reads an ended build with no entry one time", async () => {
      mockGetRun.mockResolvedValue(taskRun(undefined));
      renderPage();
      await pass(30_000);
      expect(mockGetRun).toHaveBeenCalledTimes(1);
    });
  });
});

describe("approval facts", () => {
  const open = async () => {
    await waitFor(() => expect(stageNode("Review")).not.toBeNull());
    fireEvent.click(stageNode("Review")!);
  };
  const approval = createTaskApproval();

  it("The panel shows the change before an answer", async () => {
    grant(TASK_WRITER);
    mockGetRun.mockResolvedValue(taskRun([waitingTask()], RUNNING));
    approvalsBy({ [TASK_RUN_ID]: [approval] });
    renderPage();
    await open();
    const p = within(taskPanel()!);
    expect(await p.findByText("Update the dependencies")).toBeInTheDocument();
    for (const text of ["https://git.example/acme/api.git", "The default branch", "varroa/dependency-update/1", "2 files, +12 −3 lines"]) {
      expect(p.getByText(text)).toBeInTheDocument();
    }
    expect(within(p.getByRole("list", { name: "Commits" })).getAllByRole("listitem")).toHaveLength(1);
    expect(within(p.getByRole("list", { name: "Changed files" })).getAllByRole("listitem")).toHaveLength(2);
    expect(p.queryByText(/diff/i)).toBeNull();
    expect(mockListApprovals).toHaveBeenCalledWith({ session: TASK_RUN_ID, state: "pending" });
  });

  it("A short entry that waits for an approval", async () => {
    tenantStreamReady("open");
    grant(TASK_WRITER);
    mockGetRun.mockResolvedValue(taskRun([waitingTask()], RUNNING));
    approvalsBy({ [TASK_RUN_ID]: [approval] });
    renderPage();
    await open();
    expect(await within(taskPanel()!).findByText("Update the dependencies")).toBeInTheDocument();
    expect(taskBar()).toBeInTheDocument();

    // The reader loses the read right on the tenant of the task, so the entry becomes short.
    mockListApprovals.mockClear();
    mockGetRun.mockResolvedValue(taskRun([createShortRunTask({ state: "waiting_approval" })], RUNNING));
    await runFrames({ ...taskEvent("run-1"), type: "stage" });
    await waitFor(() => expect(within(taskPanel()!).getByRole("article").textContent).toBe("dependency-updateWaiting for approval"));
    expect(screen.queryByText("Update the dependencies")).toBeNull();
    expect(screen.queryByRole("button", { name: /Approve|Deny/ })).toBeNull();
    expect(mockListApprovals).not.toHaveBeenCalled();
  });

  it("The approvals read is refused after the selection", async () => {
    tenantStreamReady("open");
    grant(TASK_WRITER);
    mockGetRun.mockResolvedValue(taskRun([waitingTask()], RUNNING));
    approvalsBy({ [TASK_RUN_ID]: [approval] });
    renderPage();
    await open();
    expect(await within(taskPanel()!).findByText("Update the dependencies")).toBeInTheDocument();
    mockListApprovals.mockRejectedValue(new ApiError(404, "not found", null));
    await runFrames(taskEvent("run-1"));
    await waitFor(() => expect(screen.queryByText("Update the dependencies")).toBeNull());
    expect(taskPanel()).toBeInTheDocument();
    expect(taskBar()).toBeNull();
    expect(screen.queryByRole("button", { name: /Approve|Deny/ })).toBeNull();
  });

  it("an entry that waits again shows nothing of its earlier approval", async () => {
    tenantStreamReady("open");
    grant(TASK_WRITER);
    mockGetRun.mockResolvedValue(taskRun([waitingTask()], RUNNING));
    approvalsBy({ [TASK_RUN_ID]: [approval] });
    renderPage();
    await waitFor(() => expect(taskBar()).toBeInTheDocument());
    mockGetRun.mockResolvedValue(taskRun([createRunTask()], RUNNING));
    await runFrames(taskEvent("run-1"));
    await waitFor(() => expect(taskBar()).toBeNull());
    mockListApprovals.mockReturnValue(new Promise(() => {}));
    mockGetRun.mockResolvedValue(taskRun([waitingTask()], RUNNING));
    await runFrames(taskEvent("run-1"));
    await waitFor(() => expect(stageNode("Review")).toHaveTextContent("Waiting for approval"));
    expect(taskBar()).toBeNull();
  });
});

describe.each([
  ["with the write right on the task tenant", TASK_WRITER, true],
  ["with the write right on the build tenant alone", BUILD_WRITER, false],
] as const)("approval bar %s", (_, rights, answers) => {
  const expectAnswers = (rows: number) => {
    expect(screen.queryAllByRole("button", { name: "Approve" })).toHaveLength(answers ? rows : 0);
    expect(screen.queryAllByRole("button", { name: "Deny" })).toHaveLength(answers ? rows : 0);
    expect(screen.queryAllByText("A person with write permission on the tenant tenant-a can answer.")).toHaveLength(answers ? 0 : 1);
  };
  const show = async (entries: RunAgentTask[], approvals: Record<string, AssistantApproval[]>, over: Partial<RunDetail> = {}, entry?: InitialEntry) => {
    grant(rights);
    mockGetRun.mockResolvedValue(taskRun(entries, { ...RUNNING, ...over }));
    approvalsBy(approvals);
    renderPage(entry);
    await waitFor(() => expect(taskBar()).toBeInTheDocument());
  };
  const link = () => screen.getByRole("link", { name: "Show the change of dependency-update" });

  it("The place of the bar", async () => {
    await show([waitingTask()], { [TASK_RUN_ID]: [createTaskApproval()] });
    expect(screen.getByRole("heading", { level: 1 }).compareDocumentPosition(taskBar()!)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    expect(taskBar()!.compareDocumentPosition(screen.getByRole("heading", { name: "Pipeline" }))).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    expect(taskBar()).toHaveTextContent(/dependency-update.*Update the dependencies.*varroa\/dependency-update\/1/);
    expectAnswers(1);
  });

  it("Two approvals at one time", async () => {
    const early = createTaskApproval({ id: "z", sessionId: "r-docs", requestedAt: "2026-12-20T10:00:00Z" });
    const late = createTaskApproval({ id: "b", sessionId: "r-review", requestedAt: "2026-12-20T10:00:05Z" });
    const same = createTaskApproval({ id: "a", sessionId: "r-lint", requestedAt: "2026-12-20T10:00:05Z" });
    await show(
      [
        waitingTask({ stepId: "1", task: "review", runId: "r-review" }),
        waitingTask({ stepId: "2", task: "lint", runId: "r-lint" }),
        waitingTask({ stepId: "3", task: "docs", runId: "r-docs" }),
      ],
      { "r-docs": [early], "r-review": [late], "r-lint": [same] },
    );
    await waitFor(() => expect(within(taskBar()!).getAllByRole("listitem")).toHaveLength(3));
    expect(within(taskBar()!).getAllByRole("listitem").map((li) => li.querySelector("strong")?.textContent)).toEqual(["docs", "lint", "review"]);
    expectAnswers(3);
  });

  it("The row of a follow-up push", async () => {
    await show([waitingTask()], { [TASK_RUN_ID]: [createFollowUpApproval()] });
    const row = within(taskBar()!).getByRole("listitem");
    expect(row).toHaveTextContent("2 commits to pull request #41");
    expect(row).toHaveTextContent("varroa/dependency-update/1");
    expect(within(row).getByRole("link", { name: "#41" })).toHaveAttribute("href", "https://git.example/acme/api/pulls/41");
    expect(Array.from(row.querySelectorAll("bdi")).map((b) => b.textContent)).toEqual(["varroa/dependency-update/1"]);
    expectAnswers(1);
  });

  it("The link works from another tab", async () => {
    stubFrameWidth(900);
    await show([waitingTask()], { [TASK_RUN_ID]: [createTaskApproval()] }, {}, "/pipelines/payments/checkout-api%2Fmain/run-1?tab=tests");
    expect(taskPanel()).toBeNull();
    fireEvent.click(link());
    expect(taskPanel()).toHaveAccessibleName("Agent tasks in Review");
    await waitFor(() => expect(stageNode("Review")).toHaveAttribute("aria-current", "true"));
    expect(document.querySelector("nav svg")!.compareDocumentPosition(taskPanel()!)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    vi.unstubAllGlobals();
  });

  it("The link of a task run with no stage", async () => {
    await show([waitingTask({ stageId: "" })], { [TASK_RUN_ID]: [createTaskApproval()] });
    fireEvent.click(link());
    const block = screen.getByRole("region", { name: "Tasks outside a stage" });
    expect(document.activeElement).toBe(within(block).getAllByRole("listitem")[0]);
    expect(within(block).getByText("Update the dependencies")).toBeInTheDocument();
  });

  it("An approval link with no stage keeps the log", async () => {
    await show([waitingTask({ stageId: "" })], { [TASK_RUN_ID]: [createTaskApproval()] });
    act(() => {
      logFrame({ type: "meta", data: { status: "RUNNING" } });
      for (const s of taskStages) logFrame({ type: "stage", data: { stageId: s.stageId, name: s.name, status: s.status } });
      logFrame({ type: "line", data: { n: 1, stage: "1", text: "one", ts: "2026-01-01T00:00:00Z", off: 0 } });
      logFrame({ type: "line", data: { n: 2, stage: "2", text: "two", ts: "2026-01-01T00:00:01Z", off: 10 } });
    });
    const state = () => [
      screen.getByRole("button", { name: "Follow" }).getAttribute("aria-pressed"),
      Array.from(document.querySelectorAll("nav [aria-current]")).map((n) => (n as HTMLElement).dataset.key),
      screen.getByRole("tab", { selected: true }).textContent,
    ];
    const before = state();
    fireEvent.click(link());
    expect(state()).toEqual(before);
    expect(mockNavigate).not.toHaveBeenCalled();
  });

  it("A nested node of a small run", async () => {
    stubFrameWidth(900);
    const stages = [...taskStages, { stageId: "3", name: "Inner", status: "IN_PROGRESS", parentId: "1", startedAt: "2026-01-01T00:00:02Z" }];
    await show([waitingTask({ stageId: "3" })], { [TASK_RUN_ID]: [createTaskApproval()] }, { stages });
    const heading = () => screen.getByRole("button", { name: /^Stages in Build/ });
    // The mark can hold the heading open, so the user closes it first.
    if (heading().getAttribute("aria-expanded") === "true") fireEvent.click(heading());
    expect(heading()).toHaveAttribute("aria-expanded", "false");
    fireEvent.click(link());
    expect(heading()).toHaveAttribute("aria-expanded", "true");
    expect(taskPanel()).toHaveAccessibleName("Agent tasks in Inner");
    vi.unstubAllGlobals();
  });

  it("An approval link opens a bundle", async () => {
    stubFrameWidth(900);
    const branch = (stageId: string, parentId: string, name: string) =>
      ({ stageId, parentId, name, nodeType: "parallel", status: "SUCCESS", startedAt: "2026-01-02T00:00:00Z", durationMs: 1 });
    const stages = [
      ...Array.from({ length: 300 }, (_, i) => ({
        stageId: String(i + 1), name: `S${i + 1}`, status: "SUCCESS",
        startedAt: new Date(Date.parse("2026-01-01T00:00:00Z") + i * 1000).toISOString(), durationMs: 1000,
      })),
      branch("401", "7", "Unit"),
      branch("402", "9", "Agent review"),
    ];
    await show([waitingTask({ stageId: "402" })], { [TASK_RUN_ID]: [createTaskApproval()] }, { stages });
    const bundle = (name: string) => screen.getByRole("button", { name: new RegExp(`^Branches in ${name},`) });
    fireEvent.click(bundle("S7"));
    expect(bundle("S7")).toHaveAttribute("aria-expanded", "true");
    fireEvent.click(link());
    expect(bundle("S9")).toHaveAttribute("aria-expanded", "true");
    expect(bundle("S7")).toHaveAttribute("aria-expanded", "false");
    expect(taskPanel()).toHaveAccessibleName("Agent tasks in Agent review");
    vi.unstubAllGlobals();
  });
});

describe("approval bar", () => {
  it("A reader cannot answer", async () => {
    grant({ payments: "read", "tenant-a": "read" });
    mockGetRun.mockResolvedValue(taskRun([waitingTask()], RUNNING));
    approvalsBy({ [TASK_RUN_ID]: [createTaskApproval()] });
    renderPage();
    await waitFor(() => expect(taskBar()).toHaveTextContent("Update the dependencies"));
    expect(within(taskBar()!).queryByRole("button")).toBeNull();
    expect(within(taskBar()!).queryByRole("textbox")).toBeNull();
    expect(within(taskBar()!).getByText("A person with write permission on the tenant tenant-a can answer.")).toBeInTheDocument();
  });

  it("A reader with a short entry gets no row", async () => {
    grant(TASK_WRITER);
    mockGetRun.mockResolvedValue(taskRun([createShortRunTask({ state: "waiting_approval" })], RUNNING));
    renderPage();
    await waitFor(() => expect(stageNode("Review")).toHaveTextContent("Waiting for approval"));
    expect(mockListApprovals).not.toHaveBeenCalled();
    expect(taskBar()).toBeNull();
  });

  it("a stage fragment in the address opens the panel", async () => {
    mockGetRun.mockResolvedValue(taskRun([createRunTask()]));
    renderPage("/pipelines/payments/checkout-api%2Fmain/run-1#stage-2");
    await waitFor(() => expect(taskPanel()).toHaveAccessibleName("Agent tasks in Review"));
  });
});

describe("the panel of a stage in the address", () => {
  const PATH = "/pipelines/payments/checkout-api%2Fmain/run-1";
  beforeEach(() => void mockNavigate.mockImplementation((to, options) => realNavigate.current(to, options)));
  afterEach(() => void mockNavigate.mockReset());
  const show = async (entry: string, run = taskRun([createRunTask()], RUNNING)) => {
    tenantStreamReady("open");
    mockGetRun.mockResolvedValue(run);
    renderPage(entry);
    await screen.findByText(/Build #42/);
  };
  const next = async (run: RunDetail) => {
    mockGetRun.mockResolvedValue(run);
    await runFrames(taskEvent("run-1"));
  };
  const late = { ...RUNNING, stages: [...taskStages, { stageId: "19", name: "Late", status: "IN_PROGRESS" }] };

  it("opens one time when the stage and the task run arrive after the address", async () => {
    await show(`${PATH}#stage-19`);
    expect(taskPanel()).toBeNull();
    await next(taskRun([createRunTask()], late));
    await waitFor(() => expect(stageNode("Late")).toBeInTheDocument());
    expect(taskPanel()).toBeNull();
    await next(taskRun([createRunTask({ stageId: "19" })], late));
    await waitFor(() => expect(taskPanel()).toHaveAccessibleName("Agent tasks in Late"));
    fireEvent.click(screen.getByRole("button", { name: "Close the task details" }));
    await next(taskRun([createRunTask({ stageId: "19", state: "completed" })], late));
    await waitFor(() => expect(stageNode("Late")).toHaveTextContent("Completed"));
    expect(taskPanel()).toBeNull();
  });

  it("a selection of the person replaces a stage that did not arrive", async () => {
    await show(`${PATH}#stage-19`);
    fireEvent.click(stageNode("Review")!);
    await next(taskRun([createRunTask(), createRunTask({ stepId: "b", stageId: "19" })], late));
    await waitFor(() => expect(stageNode("Late")).toBeInTheDocument());
    expect(taskPanel()).toHaveAccessibleName("Agent tasks in Review");
  });

  it("a change of the tab drops a stage that did not arrive", async () => {
    await show(`${PATH}#stage-19`);
    fireEvent.click(screen.getByRole("tab", { name: /^Tests/ }));
    await next(taskRun([createRunTask({ stageId: "19" })], late));
    await waitFor(() => expect(stageNode("Late")).toHaveTextContent("Running"));
    expect(taskPanel()).toBeNull();
  });

  it("closes for Back, and stays for a change of the tab", async () => {
    await show(PATH);
    act(() => realNavigate.current("#stage-2"));
    expect(taskPanel()).toBeInTheDocument();
    fireEvent.click(screen.getByRole("tab", { name: /^Tests/ }));
    expect(taskPanel()).toBeInTheDocument();
    act(() => realNavigate.current(-1));
    expect(taskPanel()).toBeInTheDocument();
    act(() => realNavigate.current(-1));
    expect(taskPanel()).toBeNull();
  });

  it("Back keeps a panel that the person opened", async () => {
    await show(PATH);
    act(() => realNavigate.current("#stage-1"));
    fireEvent.click(stageNode("Review")!);
    act(() => realNavigate.current(-1));
    expect(taskPanel()).toHaveAccessibleName("Agent tasks in Review");
  });
});

describe("header pill", () => {
  const show = async (agentTasks: RunAgentTask[], over: Partial<RunDetail>) => {
    mockGetRun.mockResolvedValue(taskRun(agentTasks, over));
    approvalsBy({ [TASK_RUN_ID]: [createTaskApproval()] });
    renderPage();
    await waitFor(() => expect(taskBar()).toBeInTheDocument());
  };

  it("A waited task run waits for a person", async () => {
    await show([waitingTask()], RUNNING);
    expect(pill()).toBe("Waiting for approval");
    expect(taskBar()).toHaveAccessibleName("The build waits for approval");
  });

  it("A started task run waits for a person", async () => {
    await show([waitingTask({ startMode: "started", waited: false })], RUNNING);
    expect(pill()).toBe("Running");
    expect(taskBar()).toHaveAccessibleName("An agent task waits for approval");
  });

  it("An ended build keeps its result", async () => {
    await show([waitingTask({ startMode: "started", waited: false })], {});
    expect(pill()).toBe("Passed");
  });
});

describe("ended build", () => {
  const LATE_2 = "00000000-0000-7000-8000-0000000000b2";
  const late = (stepId: string, over: Partial<RunAgentTask> = {}) =>
    createRunTask({ stepId, startMode: "started", waited: false, ...over });
  const head = () => document.querySelector(`.${styles.head}`)!;

  it("Two task runs outlive the build", async () => {
    mockGetRun.mockResolvedValue(taskRun([late("a"), late("b", { state: "waiting_approval", runId: LATE_2, task: "release-notes" })]));
    approvalsBy({ [LATE_2]: [createTaskApproval({ sessionId: LATE_2 })] });
    renderPage();
    await waitFor(() => expect(taskBar()).toBeInTheDocument());
    expect(pill()).toBe("Passed");
    expect(within(head() as HTMLElement).getByText("2 task runs still run")).toBeInTheDocument();
    const rows = within(taskBar()!).getAllByRole("listitem");
    expect(rows).toHaveLength(1);
    expect(rows[0]).toHaveTextContent("release-notes");
  });

  it("The last task run ends", async () => {
    tenantStreamReady("open");
    mockGetRun.mockResolvedValue(taskRun([late("a", { state: "completed" }), late("b")]));
    renderPage();
    expect(await screen.findByText("1 task run still runs")).toBeInTheDocument();
    mockGetRun.mockResolvedValue(taskRun([late("a", { state: "completed" }), late("b", { state: "failed" })]));
    await runFrames(taskEvent("run-1"));
    await waitFor(() => expect(head()).not.toHaveTextContent(/task run/));
    // The failed task run changes no result, and the graph keeps both task runs.
    expect(pill()).toBe("Passed");
    expect(Array.from(document.querySelectorAll("[data-hang] [class*=hangState]")).map((s) => s.textContent)).toEqual(["Completed", "Failed"]);
  });

  it("the head names no task run of a running build, and no waited one", async () => {
    mockGetRun.mockResolvedValue(taskRun([late("a")], RUNNING));
    const { unmount } = renderPage();
    await waitFor(() => expect(stageNode("Review")).toHaveTextContent("Running"));
    expect(head()).not.toHaveTextContent(/task run/);
    expect(document.querySelector("[data-hang]")).toBeNull();
    unmount();
    mockGetRun.mockResolvedValue(taskRun([createRunTask()]));
    renderPage();
    await waitFor(() => expect(stageNode("Review")).toHaveTextContent("Running"));
    expect(head()).not.toHaveTextContent(/task run/);
  });
});

describe("answer", () => {
  const approval = createTaskApproval();
  const show = async () => {
    grant(TASK_WRITER);
    mockGetRun.mockResolvedValue(taskRun([waitingTask({ task: "tenant-a/dependency-update" })], RUNNING));
    approvalsBy({ [TASK_RUN_ID]: [approval] });
    const { qc } = renderPage();
    await screen.findByRole("button", { name: "Approve" });
    mockGetRun.mockClear();
    mockListApprovals.mockClear();
    // The queries of the task pages that the answer makes stale, and one of another task.
    const runs = ["agent-task-runs", "tenant-a", "agents-a", "dependency-update", "list"];
    const detail = ["agent-task", "tenant-a", "dependency-update"];
    const other = ["agent-task-runs", "tenant-a", "agents-a", "review", "list"];
    for (const key of [runs, detail, other]) qc.setQueryData(key, {});
    return () => [runs, detail, other].map((key) => qc.getQueryState(key)?.isInvalidated);
  };
  const reads = async () => {
    await waitFor(() => expect(mockGetRun).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(mockListApprovals).toHaveBeenCalledTimes(1));
  };

  it("A person approves on the build page", async () => {
    const stale = await show();
    mockApprove.mockImplementation(async () => {
      approvalsBy({});
      return { result: { isError: false, content: "" } };
    });
    fireEvent.click(screen.getByRole("button", { name: "Approve" }));
    await waitFor(() => expect(taskBar()).toBeNull());
    expect(mockApprove).toHaveBeenCalledWith(approval.id);
    await reads();
    expect(stale()).toEqual([true, true, false]);
    await waitFor(() => expect(mockToast).toHaveBeenCalledWith("The pull request is open."));
  });

  it("The approve route refuses the answer", async () => {
    const stale = await show();
    mockApprove.mockRejectedValue(new ApiError(409, "busy", { error: "busy", code: "assistant_busy" }));
    fireEvent.click(screen.getByRole("button", { name: "Approve" }));
    const row = within(taskBar()!).getByRole("listitem");
    expect(await within(row).findByRole("alert")).toHaveTextContent("Another person is approving this run.");
    await reads();
    expect(stale()).toEqual([true, true, false]);
    expect(mockToast).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "Approve" })).toBeEnabled();
  });

  it("a refusal of an approval that is gone shows as a toast", async () => {
    await show();
    mockApprove.mockImplementation(async () => {
      approvalsBy({});
      throw new ApiError(404, "gone", null);
    });
    fireEvent.click(screen.getByRole("button", { name: "Approve" }));
    await waitFor(() => expect(mockToast).toHaveBeenCalledWith("This approval is not available."));
    expect(taskBar()).toBeNull();
  });

  it("A denied task run", async () => {
    await show();
    mockDeny.mockImplementation(async () => {
      approvalsBy({});
      mockGetRun.mockResolvedValue(taskRun([createRunTask({ state: "cancelled" })], RUNNING));
      return {};
    });
    fireEvent.change(screen.getByRole("textbox", { name: "Reason for the denial of tenant-a/dependency-update" }), { target: { value: "no" } });
    fireEvent.click(screen.getByRole("button", { name: "Deny" }));
    await waitFor(() => expect(stageNode("Review")).toHaveTextContent("Cancelled"));
    expect(mockDeny).toHaveBeenCalledWith(approval.id, { reason: "no" });
    expect(taskBar()).toBeNull();
    await reads();
  });
});

describe("controls", () => {
  const show = async (agentTasks: RunAgentTask[] | undefined, over: Partial<RunDetail>, control: string) => {
    mockGetRun.mockResolvedValue(taskRun(agentTasks, over));
    mockCancelRun.mockResolvedValue(undefined);
    mockRerunRun.mockResolvedValue({ runId: "run-9" });
    renderPage();
    const button = await screen.findByRole("button", { name: control });
    button.focus();
    fireEvent.click(button);
    return button;
  };
  const dialog = () => screen.queryByRole("alertdialog");

  it("The cancel names both counts", async () => {
    const button = await show(
      [createRunTask({ stepId: "a" }), waitingTask({ stepId: "b" }), createRunTask({ stepId: "c", startMode: "started", waited: false })],
      RUNNING, "Cancel",
    );
    expect(dialog()).toHaveAccessibleDescription("2 waited task runs are cancelled. 1 started task run continues.");
    expect(mockCancelRun).not.toHaveBeenCalled();
    fireEvent.click(within(dialog()!).getByRole("button", { name: "Back" }));
    expect(dialog()).toBeNull();
    expect(button).toHaveFocus();
    fireEvent.click(button);
    fireEvent.click(within(dialog()!).getByRole("button", { name: "Cancel build" }));
    await waitFor(() => expect(mockCancelRun).toHaveBeenCalledTimes(1));
  });

  it("a step whose fourth attempt waits counts as one task run", async () => {
    const skipped = [1, 2, 3].map((attempt) => createRunTask({ attempt, state: "skipped", skipReason: "concurrency", runId: `r${attempt}` }));
    approvalsBy({ [TASK_RUN_ID]: [createTaskApproval()] });
    await show([...skipped, waitingTask({ attempt: 4 })], RUNNING, "Cancel");
    expect(dialog()).toHaveAccessibleDescription("1 waited task run is cancelled.");
    fireEvent.click(within(dialog()!).getByRole("button", { name: "Back" }));
    await waitFor(() => expect(within(taskBar()!).getAllByRole("listitem")).toHaveLength(1));
    expect(pill()).toBe("Waiting for approval");
    expect(stageNode("Review")).toHaveAccessibleName(/\. 1 agent task: dependency-update Waiting for approval$/);
  });

  it("an open confirmation shows the text of the present record", async () => {
    tenantStreamReady("open");
    await show([createRunTask()], RUNNING, "Cancel");
    expect(dialog()).toHaveAccessibleDescription("1 waited task run is cancelled.");
    mockGetRun.mockResolvedValue(taskRun([createRunTask({ state: "completed" })], RUNNING));
    await runFrames(taskEvent("run-1"));
    await waitFor(() => expect(dialog()).toHaveAccessibleDescription("The cancel stops the build."));
  });

  it("A joined task run counts as waited", async () => {
    await show([createRunTask({ startMode: "started", waited: true })], RUNNING, "Cancel");
    expect(dialog()).toHaveAccessibleDescription("1 waited task run is cancelled.");
  });

  it("A cancel with short entries only", async () => {
    await show([createShortRunTask()], RUNNING, "Cancel");
    expect(dialog()).toHaveAccessibleDescription("The cancel is also requested for each other task run that the build waits for.");
    expect(dialog()!.textContent).not.toMatch(/\d/);
    expect(mockCancelRun).not.toHaveBeenCalled();
  });

  it("A cancel with ended task runs asks nothing", async () => {
    await show([createRunTask({ state: "completed" })], RUNNING, "Cancel");
    expect(dialog()).toBeNull();
    await waitFor(() => expect(mockCancelRun).toHaveBeenCalledTimes(1));
  });

  it("A re-run asks first", async () => {
    await show([createRunTask({ state: "completed" })], {}, "Re-run");
    expect(dialog()).toHaveAccessibleDescription("The new build starts new task runs.");
    expect(mockRerunRun).not.toHaveBeenCalled();
    fireEvent.click(within(dialog()!).getByRole("button", { name: "Re-run" }));
    await waitFor(() => expect(mockRerunRun).toHaveBeenCalledTimes(1));
  });

  it("A restart says that it starts new task runs", async () => {
    mockGetRunRestart.mockResolvedValue({ restartable: true, stages: ["Build"] });
    mockGetRunScript.mockResolvedValue({ script: "x", loadedScripts: {}, definitionKind: "script", replayable: true });
    await show([createRunTask({ state: "completed" })], {}, "Restart from stage");
    const restart = screen.getByRole("dialog", { name: "Restart this build from a stage" });
    expect(within(restart).getByText("The new build starts new task runs.")).toBeInTheDocument();
    expect(dialog()).toBeNull();
    fireEvent.click(within(restart).getByRole("button", { name: "Close" }));
    fireEvent.click(await screen.findByRole("button", { name: "Replay" }));
    expect(screen.getByRole("dialog")).toHaveTextContent("The new build starts new task runs.");
    expect(dialog()).toBeNull();
  });

  it("A build with no task run", async () => {
    await show(undefined, RUNNING, "Cancel");
    await waitFor(() => expect(mockCancelRun).toHaveBeenCalledTimes(1));
    expect(dialog()).toBeNull();
  });

  it("a re-run of a build with no task run acts at once", async () => {
    await show(undefined, {}, "Re-run");
    await waitFor(() => expect(mockRerunRun).toHaveBeenCalledTimes(1));
    expect(dialog()).toBeNull();
  });
});

describe("no task element", () => {
  const expectPlain = () => {
    expect(document.querySelector('[data-mark], [data-task-line], [data-panel], [data-hang], .lucide-bot')).toBeNull();
    expect(taskBar()).toBeNull();
    expect(screen.queryByRole("region", { name: "Tasks outside a stage" })).toBeNull();
    expect(document.body.textContent).not.toMatch(/task/i);
    expect(mockListApprovals).not.toHaveBeenCalled();
  };

  it.each([900, 400])("The feature is off in a frame of %i pixels", async (width) => {
    stubFrameWidth(width);
    mockGetRun.mockResolvedValue(taskRun(undefined));
    renderPage();
    await waitFor(() => expect(stageNode("Review")).not.toBeNull());
    act(() => {
      logFrame({ type: "meta", data: { status: "COMPLETED" } });
      for (const s of taskStages) logFrame({ type: "stage", data: { stageId: s.stageId, name: s.name, status: s.status } });
      logFrame({ type: "line", data: { n: 1, stage: "1", text: "one", ts: "2026-01-01T00:00:00Z", off: 0 } });
      logFrame({ type: "line", data: { n: 2, stage: "2", text: "two", ts: "2026-01-01T00:00:01Z", off: 10 } });
    });
    fireEvent.click(stageNode("Review")!);
    await waitFor(() => expect(stageNode("Review")).toHaveAttribute("aria-current", "true"));
    expect(stageNode("Review")).not.toHaveAttribute("aria-expanded");
    expectPlain();
    vi.unstubAllGlobals();
  });

  it("A turn-off hides the task runs of a build", async () => {
    tenantStreamReady("open");
    mockGetRun.mockResolvedValue(taskRun([createRunTask({ waited: false })]));
    renderPage();
    await waitFor(() => expect(stageNode("Review")).toHaveTextContent("Running"));
    fireEvent.click(stageNode("Review")!);
    mockGetRun.mockResolvedValue(taskRun(undefined));
    await runFrames(taskEvent("run-1"));
    await waitFor(() => expect(stageNode("Review")).not.toHaveTextContent("Running"));
    expectPlain();
  });
});
