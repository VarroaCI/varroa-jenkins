import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, render, screen, waitFor, fireEvent } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import ControllerWizard from "./ControllerWizard";
import { ApiError } from "../hooks/useApi";

const mockNavigate = vi.fn();
vi.mock("react-router-dom", () => ({
  useNavigate: () => mockNavigate,
}));

const mockGetProvisioningConfig = vi.fn();
const mockGetDeployableNamespaces = vi.fn();
const mockGetController = vi.fn();
const mockListComposedBundles = vi.fn();
const mockListCatalogItems = vi.fn();
const mockListControllerClasses = vi.fn();
const mockListGroups = vi.fn();
const mockPreviewComposedBundle = vi.fn();
const mockPreviewControllerOverlay = vi.fn();
const mockPreflightController = vi.fn();
const mockRenderController = vi.fn();
const mockCreateController = vi.fn();

const mockBffFetch = vi.fn();
vi.mock("../hooks/useApi", async () => {
  const actual = await vi.importActual<typeof import("../hooks/useApi")>("../hooks/useApi");
  return { ...actual, bffFetch: (...args: unknown[]) => mockBffFetch(...args) };
});

const mockUseClustersData = { data: [{name:"core",core:true,healthy:true,lastHeartbeat:"2025-01-01T00:00:00Z",operatorVersion:"1.0",k8sVersion:"1.28",controllerCount:5,connectedCount:4,state:"active"}], isLoading: false, isError: false };
vi.mock("../hooks/useClusters", () => ({ useClusters: () => mockUseClustersData, coreOf: (c: unknown[]) => c?.find((c2: any) => c2.core) }));

vi.mock("../api/client", () => ({
  listClusters: vi.fn(),
  getProvisioningConfig: () => mockGetProvisioningConfig(),
  getDeployableNamespaces: (cluster: string) => mockGetDeployableNamespaces(cluster),
  getController: (...args: unknown[]) => mockGetController(...args),
  listComposedBundles: () => mockListComposedBundles(),
  listCatalogItems: () => mockListCatalogItems(),
  listControllerClasses: (c: string) => mockListControllerClasses(c),
  listGroups: () => mockListGroups(),
  previewComposedBundle: (...args: unknown[]) => mockPreviewComposedBundle(...args),
  previewControllerOverlay: (...args: unknown[]) => mockPreviewControllerOverlay(...args),
  preflightController: (...args: unknown[]) => mockPreflightController(...args),
  renderController: (...args: unknown[]) => mockRenderController(...args),
  createController: (...args: unknown[]) => mockCreateController(...args),
  controllerEventsUrl: (_ns: string, _name: string) => "/api/v1/controllers/test-ns/test-ctrl/events",
}));

const DEFAULT_CONFIG = {
  rootDomain: "jenkins.example.com",
  dashboardHost: "varroa.example.com",
  defaultNamespace: "varroa",
  namespaces: ["varroa", "varroa-tenants"],
  defaultVersion: "2.479.3",
  versions: [
    { version: "2.479.3", channel: "lts", recommended: true, eol: "" },
    { version: "2.462.3", channel: "lts", recommended: false, eol: "2026-10-01" },
  ],
  sizePresets: [
    { name: "S", cpu: "1", memory: "2Gi", storage: "10Gi" },
    { name: "M", cpu: "2", memory: "4Gi", storage: "20Gi" },
  ],
  injectedVariables: ["varroa_controller_name"],
};

beforeEach(() => {
  mockNavigate.mockReset();
  mockBffFetch.mockResolvedValue({ ticket: "tkn", expiresInSeconds: 120 });
  // Clear accumulated call history so tests asserting mock.calls[0] see only
  // their own invocation (multiple tests drive createController/preview).
  mockCreateController.mockClear();
  mockBffFetch.mockClear();
  mockGetController.mockClear();
  mockPreviewComposedBundle.mockClear();
  mockListComposedBundles.mockClear();
  mockGetProvisioningConfig.mockResolvedValue(DEFAULT_CONFIG);
  mockGetDeployableNamespaces.mockResolvedValue({
    namespaces: ["varroa", "varroa-tenants"],
    defaultNamespace: "varroa",
    allowFreeform: false,
    degraded: false,
  });
  mockGetController.mockRejectedValue(new Error("not found"));
  mockListComposedBundles.mockResolvedValue({ items: [] });
  mockListCatalogItems.mockResolvedValue({ items: [] });
  mockListControllerClasses.mockResolvedValue([]);
  mockListGroups.mockResolvedValue([]);
  mockPreviewComposedBundle.mockResolvedValue({
    jenkinsYaml: "jenkins:\n  url: http://example.com",
    pluginsYaml: "",
    itemsYaml: "",
    rbacYaml: "",
    missing: [],
    drifted: [],
    warnings: [],
    unresolvedVariables: [],
  });
  mockPreflightController.mockResolvedValue({ checks: [] });
  mockRenderController.mockResolvedValue("apiVersion: varroa.dev/v1alpha1\nkind: Controller\n");
  mockCreateController.mockResolvedValue({});
});

// Every wizard test drives the five-step form through userEvent, so these
// are the longest tests in the suite. A loaded CI runner crosses the 15 s
// suite default on them. The budget below applies to this file only.
vi.setConfig({ testTimeout: 60000 });

describe("ControllerWizard", () => {
  it("renders the wizard shell with stepper after config loads", async () => {
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.getByText("New controller")).toBeInTheDocument();
    });
    expect(screen.getAllByText("Basics").length).toBeGreaterThan(0);
    expect(screen.getByText("Configuration bundle")).toBeInTheDocument();
  });

  it("does not reserve the rail column on steps without rail content", async () => {
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.getByText("New controller")).toBeInTheDocument();
    });

    // The rail only carries the Timeline card on the review step. Rendering it
    // as an empty div on steps 1-4 still reserved its ~490px grid column, which
    // pushed the form card short of the stepper's right edge.
    expect(screen.queryByText("Timeline")).not.toBeInTheDocument();

    const wizard = document.querySelector('[class*="wizard"]')!;
    expect(wizard).toBeTruthy();
    // Single-column on step 1, and no empty grid child.
    expect(wizard.className).toMatch(/wizardSolo/);
    expect(wizard.className).not.toMatch(/wizardWithRail/);
    expect(wizard.children.length).toBe(1);
  });

  it("fills step 1 and navigates to step 2", async () => {
    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
  });

  it("can go back from step 2", async () => {
    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByRole("button", { name: /← Back$/ }));
    expect(screen.getByPlaceholderText("tenant-web-builds")).toBeInTheDocument();
  });

  it("navigates through all 5 steps", async () => {
    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });

    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("None"));
    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await user.type(screen.getByPlaceholderText("2"), "2");
    await user.type(screen.getByPlaceholderText("4Gi"), "4Gi");
    await user.type(screen.getByPlaceholderText("20Gi"), "20Gi");
    await user.click(screen.getByRole("button", { name: /continue.*advanced options/i }));

    await waitFor(() => {
      expect(screen.getAllByText("Advanced options").length).toBeGreaterThan(0);
    });
    await user.click(screen.getByRole("button", { name: /continue.*review/i }));

    await waitFor(() => {
      expect(screen.getAllByText("Review & deploy").length).toBeGreaterThan(0);
    });
    expect(screen.getByRole("button", { name: /deploy controller|deployed/i })).toBeInTheDocument();
  });

  it("back link navigates to /controllers", async () => {
    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.click(screen.getByText(/back to controllers/i));
    expect(mockNavigate).toHaveBeenCalledWith("/controllers");
  });

  it("shows namespace select from config", async () => {
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    const select = screen.getByRole("combobox");
    expect(select).toBeInTheDocument();
    expect((select as HTMLSelectElement).value).toBe("varroa");
  });

  it("shows version cards from config", async () => {
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    expect(screen.getByText("2.479.3")).toBeInTheDocument();
  });

  it("calls preflight on step 5 entry", async () => {
    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("None"));
    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await user.type(screen.getByPlaceholderText("2"), "2");
    await user.type(screen.getByPlaceholderText("4Gi"), "4Gi");
    await user.type(screen.getByPlaceholderText("20Gi"), "20Gi");
    await user.click(screen.getByRole("button", { name: /continue.*advanced options/i }));
    await user.click(screen.getByRole("button", { name: /continue.*review/i }));

    await waitFor(() => {
      expect(mockPreflightController).toHaveBeenCalled();
    });
  });

  it("a refused create shows its checks in the review list and disables Deploy", async () => {
    mockCreateController.mockRejectedValueOnce(
      new ApiError(400, "The request could not be completed.", {
        error: "preflight failed",
        checks: [{ id: "quota", status: "fail", message: "requested cpu 2 exceeds remaining 1" }],
      }),
    );
    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("None"));
    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await user.type(screen.getByPlaceholderText("2"), "2");
    await user.type(screen.getByPlaceholderText("4Gi"), "4Gi");
    await user.type(screen.getByPlaceholderText("20Gi"), "20Gi");
    await user.click(screen.getByRole("button", { name: /continue.*advanced options/i }));
    await user.click(screen.getByRole("button", { name: /continue.*review/i }));
    await waitFor(() => expect(mockPreflightController).toHaveBeenCalled());

    await user.click(await screen.findByRole("button", { name: /deploy controller/i }));

    expect(await screen.findByText("Preflight checks failed.")).toBeInTheDocument();
    expect(screen.getByText("quota: requested cpu 2 exceeds remaining 1")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /deploy controller/i })).toBeDisabled();
  });

  it("downloads YAML", async () => {
    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("None"));
    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await user.type(screen.getByPlaceholderText("2"), "2");
    await user.type(screen.getByPlaceholderText("4Gi"), "4Gi");
    await user.type(screen.getByPlaceholderText("20Gi"), "20Gi");
    await user.click(screen.getByRole("button", { name: /continue.*advanced options/i }));
    await user.click(screen.getByRole("button", { name: /continue.*review/i }));

    await waitFor(() => {
      expect(mockPreflightController).toHaveBeenCalled();
    });

    const dlBtn = screen.getByRole("button", { name: /download yaml/i });
    await user.click(dlBtn);
    await waitFor(() => {
      expect(mockRenderController).toHaveBeenCalled();
    });
  });

  it("validates cpu input rejects invalid values", async () => {
    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("None"));
    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));

    const cpuInput = screen.getByPlaceholderText("2") as HTMLInputElement;
    await user.clear(cpuInput);
    await user.type(cpuInput, "abc");

    const next = screen.getByRole("button", { name: /continue.*advanced options/i });
    expect(next).toBeDisabled();
  });

  it("blocks continue past advanced options with unparsable podOverrides YAML", async () => {
    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("None"));
    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await user.type(screen.getByPlaceholderText("2"), "2");
    await user.type(screen.getByPlaceholderText("4Gi"), "4Gi");
    await user.type(screen.getByPlaceholderText("20Gi"), "20Gi");
    await user.click(screen.getByRole("button", { name: /continue.*advanced options/i }));
    await waitFor(() => {
      expect(screen.getAllByText("Advanced options").length).toBeGreaterThan(0);
    });

    fireEvent.change(screen.getByLabelText("podOverrides YAML"), { target: { value: "not: valid: yaml: [" } });

    const next = screen.getByRole("button", { name: /continue.*review/i });
    expect(next).toBeDisabled();
    expect(screen.getByText(/invalid yaml/i)).toBeInTheDocument();
  });

  it("blocks continue past advanced options with a non-numeric rolloutWave", async () => {
    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("None"));
    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await user.type(screen.getByPlaceholderText("2"), "2");
    await user.type(screen.getByPlaceholderText("4Gi"), "4Gi");
    await user.type(screen.getByPlaceholderText("20Gi"), "20Gi");
    await user.click(screen.getByRole("button", { name: /continue.*advanced options/i }));
    await waitFor(() => {
      expect(screen.getAllByText("Advanced options").length).toBeGreaterThan(0);
    });

    await user.type(screen.getByPlaceholderText("rolloutWave"), "abc");

    const next = screen.getByRole("button", { name: /continue.*review/i });
    expect(next).toBeDisabled();
    expect(screen.getByText(/must be whole numbers/i)).toBeInTheDocument();
  });

  it("renders missing/drifted banners from preview and still shows the YAML", async () => {
    mockPreviewComposedBundle.mockResolvedValue({
      jenkinsYaml: "jenkins:\n  url: http://example.com",
      pluginsYaml: "",
      itemsYaml: "",
      rbacYaml: "",
      missing: ["ghost-item"],
      drifted: ["old-item"],
      warnings: [],
      unresolvedVariables: [],
    });
    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("Compose new"));
    await user.click(screen.getByRole("button", { name: /preview merged jcasc/i }));

    await waitFor(() => {
      expect(screen.getByText(/Missing items:.*ghost-item/)).toBeInTheDocument();
    });
    expect(screen.getByText(/Drifted items:.*old-item/)).toBeInTheDocument();
    // The composed YAML still renders below the banners.
    expect(screen.getByText(/jenkins:/)).toBeInTheDocument();
  });

  it("renders no missing/drifted banners when preview returns empty arrays", async () => {
    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("Compose new"));
    await user.click(screen.getByRole("button", { name: /preview merged jcasc/i }));

    await waitFor(() => {
      expect(screen.getByText(/jenkins:/)).toBeInTheDocument();
    });
    expect(screen.queryByText(/Missing items:/)).not.toBeInTheDocument();
    expect(screen.queryByText(/Drifted items:/)).not.toBeInTheDocument();
  });

  it("emits composedBundleRef with the selected bundle's namespace", async () => {
    class MockEventSource {
      onmessage: ((e: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      close = vi.fn();
      constructor(public url: string) {}
    }
    vi.stubGlobal("EventSource", MockEventSource);

    mockListComposedBundles.mockResolvedValue({
      items: [
        {
          apiVersion: "varroa.dev/v1alpha1",
          kind: "ComposedBundle",
          metadata: { name: "platform-bundle", namespace: "varroa-system" },
          spec: { displayName: "Platform Bundle", inputs: [] },
          status: { phase: "Ready", resolvedHash: "abcdef1234567" },
        },
      ],
    });

    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));

    // Existing mode is the default; select the bundle from another namespace.
    await waitFor(() => {
      expect(screen.getByText("Platform Bundle")).toBeInTheDocument();
    });
    await user.click(screen.getByText("Platform Bundle"));

    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await user.type(screen.getByPlaceholderText("2"), "2");
    await user.type(screen.getByPlaceholderText("4Gi"), "4Gi");
    await user.type(screen.getByPlaceholderText("20Gi"), "20Gi");
    await user.click(screen.getByRole("button", { name: /continue.*advanced options/i }));
    await user.click(screen.getByRole("button", { name: /continue.*review/i }));
    await waitFor(() => {
      expect(screen.getAllByText("Review & deploy").length).toBeGreaterThan(0);
    });

    await user.click(screen.getByRole("button", { name: /deploy controller/i }));
    await waitFor(() => {
      expect(mockCreateController).toHaveBeenCalled();
    });
    const [, , body] = mockCreateController.mock.calls[0];
    expect(body.spec.composedBundleRef).toEqual({ name: "platform-bundle", namespace: "varroa-system" });

    vi.unstubAllGlobals();
  });

  // Regression for #528: the BFF requires path-mode ingress to use the
  // dashboard host, but the wizard never supplied it — a blank host submitted
  // no host at all and the create call 400ed after an all-green preflight.
  it("path mode with a blank host submits the dashboard host", async () => {
    class MockEventSource {
      onmessage: ((e: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      close = vi.fn();
      constructor(public url: string) {}
    }
    vi.stubGlobal("EventSource", MockEventSource);

    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("None"));
    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await user.type(screen.getByPlaceholderText("2"), "2");
    await user.type(screen.getByPlaceholderText("4Gi"), "4Gi");
    await user.type(screen.getByPlaceholderText("20Gi"), "20Gi");

    await user.click(screen.getByText("Path-based"));
    // The hint names the dashboard host from provisioning config.
    expect(screen.getAllByText("varroa.example.com").length).toBeGreaterThan(0);

    await user.click(screen.getByRole("button", { name: /continue.*advanced options/i }));
    await user.click(screen.getByRole("button", { name: /continue.*review/i }));
    await waitFor(() => {
      expect(screen.getAllByText("Review & deploy").length).toBeGreaterThan(0);
    });

    await user.click(screen.getByRole("button", { name: /deploy controller/i }));
    await waitFor(() => {
      expect(mockCreateController).toHaveBeenCalled();
    });
    const [, , pathBody] = mockCreateController.mock.calls[0];
    expect(pathBody.spec.ingressSpec).toMatchObject({ mode: "path", host: "varroa.example.com" });

    vi.unstubAllGlobals();
  });

  it("fills every advanced option and deploys", async () => {
    class MockEventSource {
      onmessage: ((e: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      close = vi.fn();
      constructor(public url: string) {}
    }
    vi.stubGlobal("EventSource", MockEventSource);
    mockListControllerClasses.mockResolvedValue([
      {
        apiVersion: "varroa.dev/v1alpha1",
        kind: "ControllerClass",
        metadata: { name: "prod-large" },
        spec: { resources: { requests: { cpu: "2", memory: "4Gi" } }, persistence: { size: "50Gi" } },
      },
    ]);

    // This test fills more than fifteen fields. The default per-action delay makes it
    // too slow on a loaded CI runner, so it runs with no delay between actions.
    const user = userEvent.setup({ delay: null });
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("None"));
    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await user.type(screen.getByPlaceholderText("2"), "2");
    await user.type(screen.getByPlaceholderText("4Gi"), "4Gi");
    await user.type(screen.getByPlaceholderText("20Gi"), "20Gi");
    await user.click(screen.getByRole("button", { name: /continue.*advanced options/i }));
    await waitFor(() => {
      expect(screen.getAllByText("Advanced options").length).toBeGreaterThan(0);
    });
    // The step has no lead sentence under its title.
    expect(screen.queryByText(/all optional/i)).not.toBeInTheDocument();

    await user.type(screen.getByPlaceholderText("cluster default"), "traefik");

    await user.type(screen.getByPlaceholderText("annotation key"), "nginx.ingress.kubernetes.io/rewrite-target");
    await user.type(screen.getByPlaceholderText("value"), "/");
    await user.click(screen.getByRole("button", { name: "+ Add" }));
    expect(screen.getByText("nginx.ingress.kubernetes.io/rewrite-target")).toBeInTheDocument();
    await user.click(screen.getByTitle("Remove"));
    expect(screen.queryByText("nginx.ingress.kubernetes.io/rewrite-target")).not.toBeInTheDocument();

    await user.selectOptions(screen.getByDisplayValue("Running (default)"), "Stopped");
    // Hibernated is not a power state — the wizard must not offer it.
    expect(screen.queryByRole("option", { name: "Hibernated" })).not.toBeInTheDocument();
    expect(screen.queryByRole("option", { name: "Stopped" })).toBeInTheDocument();
    await user.selectOptions(screen.getByDisplayValue("Mode: cluster default"), "automatic");
    await user.type(screen.getByPlaceholderText("interval, e.g. 30s"), "30s");
    await user.type(screen.getByPlaceholderText("rolloutWave"), "1");
    await user.type(screen.getByPlaceholderText("maxDeferSeconds"), "60");
    await user.type(screen.getByPlaceholderText("drainTimeoutSeconds"), "120");

    await waitFor(() => {
      expect(screen.getByRole("option", { name: /prod-large/ })).toBeInTheDocument();
    });
    await user.selectOptions(screen.getByLabelText("Controller class"), "prod-large");
    await user.type(screen.getByPlaceholderText("cpu"), "100m");
    await user.type(screen.getByPlaceholderText("memory"), "128Mi");

    await user.click(screen.getByRole("checkbox", { name: /backup/i }));
    await user.type(screen.getByPlaceholderText("schedule, e.g. 0 2 * * *"), "0 2 * * *");
    await user.type(screen.getByPlaceholderText("retentionDays"), "7");

    fireEvent.change(screen.getByLabelText("StatefulSet overlay YAML"), { target: { value: "spec: foo" } });

    await user.click(screen.getByRole("button", { name: /preview merge/i }));
    await waitFor(() => {
      expect(mockPreviewControllerOverlay).toHaveBeenCalled();
    });

    await user.click(screen.getByRole("button", { name: /continue.*review/i }));
    await waitFor(() => {
      expect(screen.getAllByText("Review & deploy").length).toBeGreaterThan(0);
    });

    await user.click(screen.getByRole("button", { name: /deploy controller/i }));
    await waitFor(() => {
      expect(mockCreateController).toHaveBeenCalled();
    });
    const [, , body] = mockCreateController.mock.calls[0];
    expect(body.spec.ingressSpec.ingressClassName).toBe("traefik");
    expect(body.spec.powerState).toBe("Stopped");
    expect(body.spec.reconciliationPolicy).toMatchObject({
      mode: "automatic",
      interval: "30s",
      rolloutWave: 1,
      maxDeferSeconds: 60,
      drainTimeoutSeconds: 120,
    });
    expect(body.spec.className).toBe("prod-large");
    expect(body.spec.backupSpec).toMatchObject({ enabled: true, schedule: "0 2 * * *", retentionDays: 7 });

    vi.unstubAllGlobals();
  });

  // ---- Namespace-aware catalog picker (change F) ----

  const mkItem = (name: string, ns: string, displayName: string) => ({
    name,
    namespace: ns,
    type: "jcasc",
    displayName,
    sourceRef: "test-source",
    valid: true,
  });

  async function openComposePicker(user: ReturnType<typeof userEvent.setup>) {
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("Compose new"));
    await user.click(screen.getByText(/Add catalog item/));
  }

  it("groups catalog picker items by namespace, platform first, with badges", async () => {
    mockListCatalogItems.mockResolvedValue({
      items: [
        mkItem("teamx-item", "team-x", "TenantX Item"),
        mkItem("platform-theme", "varroa-system", "Platform Theme"),
        mkItem("tenant-lib", "varroa", "Tenant Lib"),
      ],
      operatorNamespace: "varroa-system",
    });
    const user = userEvent.setup();
    await openComposePicker(user);

    // Group headers present.
    expect(await screen.findByText(/Platform \/ shared \(varroa-system\)/)).toBeInTheDocument();
    expect(screen.getByText(/varroa \(this controller\)/)).toBeInTheDocument();

    // Platform group renders first.
    const groups = document.querySelectorAll('[data-testid^="picker-group-"]');
    expect(groups.length).toBe(3);
    expect(groups[0].getAttribute("data-testid")).toBe("picker-group-__platform");

    // Items and per-namespace groups render.
    expect(screen.getByText("Platform Theme")).toBeInTheDocument();
    expect(screen.getByTestId("picker-group-team-x")).toBeInTheDocument();
  });

  it("does not stage an invalid catalog item from the picker", async () => {
    mockListCatalogItems.mockResolvedValue({
      items: [{ ...mkItem("bad-item", "varroa-system", "Bad Item"), valid: false, message: "closure incomplete: bar@2.0" }],
      operatorNamespace: "varroa-system",
    });
    const user = userEvent.setup();
    await openComposePicker(user);

    const row = await screen.findByText("Bad Item");
    const button = row.closest('button[title="closure incomplete: bar@2.0"]');
    expect(button).not.toBeNull();
    expect(button).toHaveAttribute("aria-disabled", "true");
    await user.click(row);
    // A staged item closes the picker; an ignored click leaves it open.
    expect(screen.getByPlaceholderText("Search name or source")).toBeInTheDocument();
  });

  it("does not offer a groovy item in the picker", async () => {
    mockListCatalogItems.mockResolvedValue({
      items: [
        mkItem("theme", "varroa-system", "Theme"),
        { ...mkItem("greet", "varroa-system", "Greet"), type: "groovy" },
      ],
      operatorNamespace: "varroa-system",
    });
    const user = userEvent.setup();
    await openComposePicker(user);

    expect(await screen.findByText("Theme")).toBeInTheDocument();
    expect(screen.queryByText("Greet")).not.toBeInTheDocument();
    expect(screen.getByRole("option", { name: "All types (1)" })).toBeInTheDocument();
  });

  it("adds an item with its namespace and shows it as a badge on the staged row", async () => {
    mockListCatalogItems.mockResolvedValue({
      items: [mkItem("platform-theme", "varroa-system", "Platform Theme")],
      operatorNamespace: "varroa-system",
    });
    const user = userEvent.setup();
    await openComposePicker(user);

    await user.click(await screen.findByText("Platform Theme"));

    // Picker closed; the staged input row shows the resolved (explicit-namespace)
    // item's display name and a namespace badge.
    expect(await screen.findByText("Platform Theme")).toBeInTheDocument();
    expect(screen.getAllByText("varroa-system").length).toBeGreaterThan(0);
  });

  it("renders a preview warnings banner from the preview response", async () => {
    mockListCatalogItems.mockResolvedValue({
      items: [mkItem("platform-theme", "varroa-system", "Platform Theme")],
      operatorNamespace: "varroa-system",
    });
    mockPreviewComposedBundle.mockResolvedValue({
      jenkinsYaml: "jenkins: {}",
      pluginsYaml: "",
      itemsYaml: "",
      rbacYaml: "",
      missing: [],
      drifted: [],
      warnings: ['itemRef "theme": using varroa/theme; a same-named item exists in the operator namespace (varroa-system/theme) and is shadowed'],
      unresolvedVariables: [],
    });
    const user = userEvent.setup();
    await openComposePicker(user);
    await user.click(await screen.findByText("Platform Theme"));
    await user.click(screen.getByRole("button", { name: /Preview merged JCasC/ }));

    expect(await screen.findByText(/is shadowed/)).toBeInTheDocument();
  });

  it("shows each preview error as an alert, and does not block the next step", async () => {
    mockListCatalogItems.mockResolvedValue({
      items: [mkItem("platform-theme", "varroa-system", "Platform Theme")],
      operatorNamespace: "varroa-system",
    });
    const missing = 'itemRef "ghost": catalog item not found in namespace "varroa"';
    const unread = "git input[1] (https://git.example.com/none.git): repository <none> not found";
    mockPreviewComposedBundle.mockResolvedValueOnce({
      jenkinsYaml: "jenkins: {}",
      pluginsYaml: "",
      itemsYaml: "",
      rbacYaml: "",
      missing: ["ghost"],
      drifted: [],
      warnings: [],
      errors: [missing, unread],
      unresolvedVariables: [],
    });
    const user = userEvent.setup();
    await openComposePicker(user);
    await user.click(await screen.findByText("Platform Theme"));
    await user.click(screen.getByRole("button", { name: /Preview merged JCasC/ }));

    const alert = await screen.findByRole("alert");
    expect(Array.from(alert.children, (c) => c.textContent)).toEqual([missing, unread]);
    expect(screen.getByText(/jenkins: \{\}/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /continue.*resources/i })).toBeEnabled();

    // The next preview has no error, so the alert goes away.
    await user.click(screen.getByRole("button", { name: /Preview merged JCasC/ }));
    await waitFor(() => expect(screen.queryByRole("alert")).not.toBeInTheDocument());
  });

  // Adds one Git input that the preview cannot read, and previews the bundle.
  async function previewUnreadGitInput(user: ReturnType<typeof userEvent.setup>, answer?: Promise<unknown>) {
    const result = {
      jenkinsYaml: "jenkins: {}",
      pluginsYaml: "",
      itemsYaml: "",
      rbacYaml: "",
      missing: [],
      drifted: ["old-item"],
      warnings: ["a warning"],
      errors: ["git input[0]: repository not found"],
      unresolvedVariables: ["region"],
    };
    mockPreviewComposedBundle.mockReturnValueOnce(answer ? answer.then(() => result) : Promise.resolve(result));
    await openComposePicker(user);
    await user.click(screen.getByRole("button", { name: /Add git source/i }));
    await user.type(screen.getByPlaceholderText("git@github.com:acme/tenant-jenkins"), "https://git.example.com/none.git");
    await user.click(screen.getByRole("button", { name: "Add" }));
    await user.click(screen.getByRole("button", { name: /Preview merged JCasC/ }));
  }

  function expectNoPreviewResult() {
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(screen.queryByText(/jenkins: \{\}/)).not.toBeInTheDocument();
    expect(screen.queryByText(/old-item/)).not.toBeInTheDocument();
    expect(screen.queryByText("a warning")).not.toBeInTheDocument();
  }

  it("hides the preview result after a change of the inputs, not of the variables", async () => {
    const user = userEvent.setup();
    await previewUnreadGitInput(user);
    expect(await screen.findByRole("alert")).toHaveTextContent("repository not found");

    await user.click(screen.getByText(/region/));
    expect(await screen.findByDisplayValue("region")).toBeInTheDocument();
    expect(screen.getByRole("alert")).toBeInTheDocument();
    expect(screen.getByText("a warning")).toBeInTheDocument();

    await user.click(screen.getAllByTitle("Remove")[0]);
    expectNoPreviewResult();
    // The fields of the variables stay, because a person can be filling them.
    expect(screen.getByText("Unresolved variables (required)")).toBeInTheDocument();
  });

  it("hides the preview result after a change to None and back", async () => {
    const user = userEvent.setup();
    await previewUnreadGitInput(user);
    await screen.findByRole("alert");

    await user.click(screen.getByText("None"));
    await user.click(screen.getByText("Compose new"));
    expectNoPreviewResult();
  });

  it("hides the preview result after a change of the namespace", async () => {
    const user = userEvent.setup();
    await previewUnreadGitInput(user);
    await screen.findByRole("alert");

    await user.click(screen.getByRole("button", { name: /back$/i }));
    await user.selectOptions(screen.getByDisplayValue("varroa"), "varroa-tenants");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    expectNoPreviewResult();
  });

  it("does not show a preview answer for inputs that changed during the request", async () => {
    let release = () => {};
    const user = userEvent.setup();
    await previewUnreadGitInput(user, new Promise<void>((resolve) => { release = resolve; }));
    await user.click(screen.getAllByTitle("Remove")[0]);
    release();

    expect(await screen.findByText("Unresolved variables (required)")).toBeInTheDocument();
    expectNoPreviewResult();
  });

  it("shows a failed preview request as an alert", async () => {
    mockPreviewComposedBundle.mockRejectedValueOnce(new Error("The request timed out."));
    const user = userEvent.setup();
    await openComposePicker(user);
    await user.click(screen.getByRole("button", { name: /Preview merged JCasC/ }));

    expect(await screen.findByRole("alert")).toHaveTextContent("The request timed out.");
  });

  it("renders no preview warnings banner when the response has none", async () => {
    mockListCatalogItems.mockResolvedValue({
      items: [mkItem("platform-theme", "varroa-system", "Platform Theme")],
      operatorNamespace: "varroa-system",
    });
    const user = userEvent.setup();
    await openComposePicker(user);
    await user.click(await screen.findByText("Platform Theme"));
    await user.click(screen.getByRole("button", { name: /Preview merged JCasC/ }));

    await waitFor(() => expect(mockPreviewComposedBundle).toHaveBeenCalled());
    expect(screen.queryByText(/is shadowed/)).not.toBeInTheDocument();
  });

  // ---- Multicluster wizard cluster picker (spec: "Wizard cluster picker") ----

  it("shows one row format with namespace badge, source, and version in every group, and a dash for a missing version", async () => {
    mockListCatalogItems.mockResolvedValue({
      items: [
        { ...mkItem("tenant-lib", "varroa", "Tenant Lib"), type: "item", version: "1.2.3" },
        { ...mkItem("platform-theme", "varroa-system", "Platform Theme"), type: "plugin", sourceRef: "platform-catalog" },
      ],
      operatorNamespace: "varroa-system",
    });
    const user = userEvent.setup();
    await openComposePicker(user);

    const platformRow = (await screen.findByText("Platform Theme")).closest("button")!;
    expect(platformRow).toHaveTextContent("Plugin · platform-catalog");
    expect(platformRow).toHaveTextContent("varroa-system");
    expect(platformRow).toHaveTextContent("—");

    const tenantRow = screen.getByText("Tenant Lib").closest("button")!;
    expect(tenantRow).toHaveTextContent("Item · test-source");
    expect(tenantRow).toHaveTextContent("1.2.3");

    const rows = document.querySelectorAll('[data-testid^="picker-group-"] button');
    expect(rows.length).toBe(2);
    rows.forEach((row) => {
      expect(row.querySelector('[class*="nsBadge"]')).not.toBeNull();
    });
  });

  it("hides update-center versions behind a fold until the user opens it or searches", async () => {
    mockListCatalogItems.mockResolvedValue({
      items: [
        { ...mkItem("cfg", "varroa-system", "Config Plugin"), type: "plugin", sourceRef: "varroa-update-center", pluginName: "config", version: "2144.1" },
        { ...mkItem("cfg", "varroa-system", "Config Plugin"), type: "plugin", sourceRef: "varroa-update-center", pluginName: "config", version: "2136.2" },
      ],
      operatorNamespace: "varroa-system",
    });
    const user = userEvent.setup();
    await openComposePicker(user);

    const fold = await screen.findByRole("button", { name: /Update-center plugins/ });
    expect(fold).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByText("2144.1")).not.toBeInTheDocument();
    await user.click(fold);
    expect(screen.getByText("2144.1")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: /Update-center plugins/ }));
    expect(screen.queryByText("2144.1")).not.toBeInTheDocument();

    await user.type(screen.getByPlaceholderText("Search name or source"), "config");
    expect(screen.getByText("2144.1")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /Update-center plugins/ })).toBeDisabled();
  });

  it("filters the picker by item type", async () => {
    mockListCatalogItems.mockResolvedValue({
      items: [mkItem("jobs", "varroa-system", "Jobs Item"), { ...mkItem("ag", "varroa-system", "Agent Pod"), type: "podtemplate" }],
      operatorNamespace: "varroa-system",
    });
    const user = userEvent.setup();
    await openComposePicker(user);

    await screen.findByText("Jobs Item");
    await user.selectOptions(screen.getByLabelText("Item type"), "podtemplate");
    expect(screen.queryByText("Jobs Item")).not.toBeInTheDocument();
    expect(screen.getByText("Agent Pod")).toBeInTheDocument();
  });

  // gotoAdvancedOptions runs the wizard to step 4 with no bundle.
  async function gotoAdvancedOptions(user: ReturnType<typeof userEvent.setup>) {
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("None"));
    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await user.type(screen.getByPlaceholderText("2"), "2");
    await user.type(screen.getByPlaceholderText("4Gi"), "4Gi");
    await user.type(screen.getByPlaceholderText("20Gi"), "20Gi");
    await user.click(screen.getByRole("button", { name: /continue.*advanced options/i }));
    await screen.findByLabelText("Controller class");
  }

  const prodLargeClass = {
    apiVersion: "varroa.dev/v1alpha1",
    kind: "ControllerClass",
    metadata: { name: "prod-large" },
    spec: { resources: { requests: { cpu: "2", memory: "4Gi" } }, persistence: { size: "50Gi" } },
  };

  it("offers the cluster's controller classes with a Default entry", async () => {
    mockListControllerClasses.mockResolvedValue([prodLargeClass]);
    const user = userEvent.setup();
    await gotoAdvancedOptions(user);

    const select = screen.getByLabelText("Controller class");
    await waitFor(() => {
      expect(screen.getByRole("option", { name: /prod-large/ })).toBeInTheDocument();
    });
    expect(screen.getByRole("option", { name: "Default (no class)" })).toBeInTheDocument();
    expect(select).not.toBeDisabled();
    // Default is the empty value, so the request carries no className.
    expect(select).toHaveValue("");
  });

  it("lists what the chosen class sets and marks step 3 values", async () => {
    mockListControllerClasses.mockResolvedValue([prodLargeClass]);
    const user = userEvent.setup();
    await gotoAdvancedOptions(user);

    await waitFor(() => {
      expect(screen.getByRole("option", { name: /prod-large/ })).toBeInTheDocument();
    });
    await user.selectOptions(screen.getByLabelText("Controller class"), "prod-large");
    const sets = document.querySelector("dl");
    expect(sets).not.toBeNull();
    expect(sets!).toHaveTextContent("requests cpu 2, memory 4Gi");
    expect(screen.getAllByText("step 3 value replaces it").length).toBe(2);
  });

  it("disables the class list when the cluster has no class", async () => {
    mockListControllerClasses.mockResolvedValue([]);
    const user = userEvent.setup();
    await gotoAdvancedOptions(user);

    expect(await screen.findByText(/No controller class exists on cluster/)).toBeInTheDocument();
    expect(screen.getByLabelText("Controller class")).toBeDisabled();
  });

  it("falls back to a text field when the class list read fails", async () => {
    mockListControllerClasses.mockRejectedValue(new ApiError(501, "controller-classes on remote clusters not yet supported"));
    const user = userEvent.setup();
    await gotoAdvancedOptions(user);

    const input = await screen.findByPlaceholderText("class name (optional)");
    await user.type(input, "my-class");
    expect(input).toHaveValue("my-class");
    expect(screen.getByText(/Varroa cannot list the classes of cluster/)).toBeInTheDocument();
  });

  it("marks a chosen class that the new cluster does not hold and blocks Continue", async () => {
    const savedClusters = mockUseClustersData.data;
    mockUseClustersData.data = [
      { name: "main", core: true, healthy: true, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 5, connectedCount: 4, state: "active" },
      { name: "dev-cluster", core: false, healthy: true, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 2, connectedCount: 2, state: "active" },
    ];
    mockListControllerClasses.mockImplementation(async (cluster: string) => (cluster === "main" ? [prodLargeClass] : []));
    try {
      const user = userEvent.setup();
      await gotoAdvancedOptions(user);
      await waitFor(() => {
        expect(screen.getByRole("option", { name: /prod-large/ })).toBeInTheDocument();
      });
      await user.selectOptions(screen.getByLabelText("Controller class"), "prod-large");

      // Back to Basics, switch to the other cluster, and return to step 4.
      await user.click(screen.getAllByText("Basics")[0]);
      await user.selectOptions(screen.getAllByRole("combobox")[0], "dev-cluster");
      await user.click(screen.getAllByText("Advanced options")[0]);

      expect(await screen.findByRole("option", { name: "prod-large (not on this cluster)" })).toBeInTheDocument();
      expect(screen.getByRole("button", { name: /continue/i })).toBeDisabled();
    } finally {
      mockUseClustersData.data = savedClusters;
    }
  });

  it("shows cluster picker with healthy-only options and core preselect when >= 2 clusters", async () => {
    mockUseClustersData.data = [
      { name: "main", core: true, healthy: true, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 5, connectedCount: 4, state: "active" },
      { name: "dev-cluster", core: false, healthy: true, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 2, connectedCount: 2, state: "active" },
      { name: "edge", core: false, healthy: false, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 1, connectedCount: 0, state: "active" },
    ];
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });

    const selects = screen.getAllByRole("combobox");
    const clusterSelect = selects[0];
    expect(clusterSelect).toBeInTheDocument();

    const options = Array.from(clusterSelect.querySelectorAll("option"));
    const optionValues = options.map((o) => (o as HTMLOptionElement).value);
    const optionTexts = options.map((o) => (o as HTMLOptionElement).textContent);

    expect(optionValues).toEqual(["main", "dev-cluster"]);
    expect(optionValues).not.toContain("edge");
    expect((clusterSelect as HTMLSelectElement).value).toBe("main");
    expect(optionTexts[0]).toMatch(/main.*core/i);
  });

  it("deploys controller to the selected cluster with scoped path and ticket scope", async () => {
    class MockEventSource {
      onmessage: ((e: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      close = vi.fn();
      constructor(public url: string) {}
    }
    vi.stubGlobal("EventSource", MockEventSource);

    mockUseClustersData.data = [
      { name: "main", core: true, healthy: true, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 5, connectedCount: 4, state: "active" },
      { name: "dev-cluster", core: false, healthy: true, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 2, connectedCount: 2, state: "active" },
    ];

    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });

    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "ci");

    // Pick dev-cluster from the cluster picker (first combobox)
    const clusterSelect = screen.getAllByRole("combobox")[0];
    await user.selectOptions(clusterSelect, "dev-cluster");

    // Navigate to step 2
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("None"));
    // Step 3
    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await user.type(screen.getByPlaceholderText("2"), "2");
    await user.type(screen.getByPlaceholderText("4Gi"), "4Gi");
    await user.type(screen.getByPlaceholderText("20Gi"), "20Gi");
    // Step 4
    await user.click(screen.getByRole("button", { name: /continue.*advanced options/i }));
    await waitFor(() => {
      expect(screen.getAllByText("Advanced options").length).toBeGreaterThan(0);
    });
    // Step 5
    await user.click(screen.getByRole("button", { name: /continue.*review/i }));
    await waitFor(() => {
      expect(screen.getAllByText("Review & deploy").length).toBeGreaterThan(0);
    });

    await user.click(screen.getByRole("button", { name: /deploy controller/i }));
    await waitFor(() => {
      expect(mockCreateController).toHaveBeenCalled();
    });

    // First arg to createController is the cluster
    const [createCluster] = mockCreateController.mock.calls[0];
    expect(createCluster).toBe("dev-cluster");

    // Ticket scope is controller:dev-cluster/team-a/ci
    await waitFor(() => {
      expect(mockBffFetch).toHaveBeenCalledWith(
        "/stream/ticket",
        expect.objectContaining({
          method: "POST",
          body: JSON.stringify({ scope: "controller:dev-cluster/varroa/ci" }),
        }),
      );
    });

    vi.unstubAllGlobals();
  });
  it("keeps the namespaces of the selected cluster when the read of the previous cluster ends later", async () => {
    mockUseClustersData.data = [
      { name: "main", core: true, healthy: true, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 5, connectedCount: 4, state: "active" },
      { name: "dev-cluster", core: false, healthy: true, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 2, connectedCount: 2, state: "active" },
    ];
    let resolveMain!: (value: unknown) => void;
    mockGetDeployableNamespaces.mockImplementation((cluster: string) =>
      cluster === "main"
        ? new Promise((resolve) => {
            resolveMain = resolve;
          })
        : Promise.resolve({ namespaces: ["dev-ns"], defaultNamespace: "dev-ns", allowFreeform: false, degraded: false }),
    );

    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });

    await user.selectOptions(screen.getAllByRole("combobox")[0], "dev-cluster");
    const opt = await screen.findByRole("option", { name: "dev-ns" });

    await act(async () => {
      resolveMain({ namespaces: ["main-ns"], defaultNamespace: "main-ns", allowFreeform: false, degraded: false });
      await new Promise((r) => setTimeout(r, 0));
    });

    expect(screen.queryByRole("option", { name: "main-ns" })).not.toBeInTheDocument();
    expect((opt.closest("select") as HTMLSelectElement).value).toBe("dev-ns");
  });

  it("warns when the name exists on the selected cluster", async () => {
    mockUseClustersData.data = [
      { name: "main", core: true, healthy: true, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 5, connectedCount: 4, state: "active" },
      { name: "dev-cluster", core: false, healthy: true, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 2, connectedCount: 2, state: "active" },
    ];
    mockGetController.mockImplementation((cluster: string, name: string) =>
      cluster === "dev-cluster" && name === "taken"
        ? Promise.resolve({ metadata: { name: "taken", namespace: "varroa" } })
        : Promise.reject(new Error("not found")),
    );

    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });

    await user.selectOptions(screen.getAllByRole("combobox")[0], "dev-cluster");
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "taken");

    expect(await screen.findByText(/A controller with this name already exists in varroa/)).toBeInTheDocument();
    expect(mockGetController).toHaveBeenCalledWith("dev-cluster", "taken", "varroa");
    expect(mockGetController).not.toHaveBeenCalledWith("", expect.anything(), expect.anything());
  });

  it("checks the name again when the cluster changes", async () => {
    mockUseClustersData.data = [
      { name: "main", core: true, healthy: true, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 5, connectedCount: 4, state: "active" },
      { name: "dev-cluster", core: false, healthy: true, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 2, connectedCount: 2, state: "active" },
    ];
    mockGetController.mockImplementation((cluster: string, name: string) =>
      cluster === "dev-cluster" && name === "taken"
        ? Promise.resolve({ metadata: { name: "taken", namespace: "varroa" } })
        : Promise.reject(new Error("not found")),
    );

    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });

    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "taken");
    await waitFor(() => {
      expect(mockGetController).toHaveBeenCalledWith("main", "taken", "varroa");
    });
    expect(screen.queryByText(/already exists/)).not.toBeInTheDocument();

    await user.selectOptions(screen.getAllByRole("combobox")[0], "dev-cluster");
    expect(await screen.findByText(/A controller with this name already exists in varroa/)).toBeInTheDocument();
    expect(mockGetController).toHaveBeenCalledWith("dev-cluster", "taken", "varroa");

    mockGetController.mockClear();
    await user.selectOptions(screen.getAllByRole("combobox")[0], "main");
    await waitFor(() => {
      expect(mockGetController).toHaveBeenCalledWith("main", "taken", "varroa");
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    expect(screen.queryByText(/already exists/)).not.toBeInTheDocument();
  });

  it("drops a name check answer for an earlier name", async () => {
    mockUseClustersData.data = [
      { name: "main", core: true, healthy: true, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 5, connectedCount: 4, state: "active" },
      { name: "dev-cluster", core: false, healthy: true, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 2, connectedCount: 2, state: "active" },
    ];
    let resolveEarlier!: (value: unknown) => void;
    mockGetController.mockImplementation((_cluster: string, name: string) =>
      name === "abc"
        ? new Promise((resolve) => {
            resolveEarlier = resolve;
          })
        : Promise.reject(new Error("not found")),
    );

    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });

    const nameInput = screen.getByPlaceholderText("tenant-web-builds");
    await user.type(nameInput, "abc");
    await waitFor(() => {
      expect(mockGetController).toHaveBeenCalledWith(expect.anything(), "abc", "varroa");
    });
    await user.clear(nameInput);
    await user.type(nameInput, "xyz");
    await waitFor(() => {
      expect(mockGetController).toHaveBeenCalledWith(expect.anything(), "xyz", "varroa");
    });

    await act(async () => {
      resolveEarlier({ metadata: { name: "abc", namespace: "varroa" } });
      await new Promise((r) => setTimeout(r, 0));
    });
    expect(screen.queryByText(/already exists/)).not.toBeInTheDocument();
  });

  it("renders health probes, exercises each probe toggle, and serializes startup values", async () => {
    const user = userEvent.setup();
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });

    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("None"));
    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await user.type(screen.getByPlaceholderText("2"), "2");
    await user.type(screen.getByPlaceholderText("4Gi"), "4Gi");
    await user.type(screen.getByPlaceholderText("20Gi"), "20Gi");
    await user.click(screen.getByRole("button", { name: /continue.*advanced options/i }));

    expect(screen.getByText("Health probes")).toBeInTheDocument();
    const startupEnabled = screen.getByLabelText(/enable startup probe/i);
    const readinessEnabled = screen.getByLabelText(/enable readiness probe/i);
    const livenessEnabled = screen.getByLabelText(/enable liveness probe/i);

    await user.type(screen.getByLabelText(/startup initial delay seconds/i), "11");
    await user.type(screen.getByLabelText(/startup period seconds/i), "12");
    await user.type(screen.getByLabelText(/startup timeout seconds/i), "13");
    await user.type(screen.getByLabelText(/startup failure threshold/i), "14");
    await user.type(screen.getByLabelText(/startup success threshold/i), "15");

    const startupToggle = screen.getByLabelText(/enable startup probe/i);
    await user.click(startupToggle);
    expect(screen.getByLabelText(/startup initial delay seconds/i)).toBeDisabled();
    await user.click(startupEnabled);
    expect(screen.getByLabelText(/startup initial delay seconds/i)).toBeEnabled();

    await user.click(readinessEnabled);
    expect(screen.getByLabelText(/readiness initial delay seconds/i)).toBeDisabled();
    await user.click(readinessEnabled);
    expect(screen.getByLabelText(/readiness initial delay seconds/i)).toBeEnabled();

    await user.click(livenessEnabled);
    expect(screen.getByLabelText(/liveness initial delay seconds/i)).toBeDisabled();
    await user.click(livenessEnabled);
    expect(screen.getByLabelText(/liveness initial delay seconds/i)).toBeEnabled();
    await user.click(livenessEnabled);
    expect(screen.getByLabelText(/liveness initial delay seconds/i)).toBeDisabled();

    await user.click(screen.getByRole("button", { name: /continue.*review/i }));
    await waitFor(() => {
      expect(screen.getAllByText("Review & deploy").length).toBeGreaterThan(0);
    });

    await user.click(screen.getByRole("button", { name: /deploy controller/i }));
    await waitFor(() => {
      expect(mockCreateController).toHaveBeenCalled();
    });

    const [, , body] = mockCreateController.mock.calls[0] as [string, string, { spec?: { probes?: unknown } }];
    expect(body.spec?.probes).toEqual({
      startup: {
        initialDelaySeconds: 11,
        periodSeconds: 12,
        timeoutSeconds: 13,
        failureThreshold: 14,
        successThreshold: 15,
      },
      liveness: { disabled: true },
    });
  });

  // ---- Typed pipeline-template variable widgets (add-pipeline-template-catalog-item-type) ----

  const mkItemWithVars = (
    name: string,
    ns: string,
    displayName: string,
    variables: { name: string; type?: string; allowedValues?: string[] }[],
  ) => ({
    name,
    namespace: ns,
    type: "pipeline-template",
    displayName,
    sourceRef: "test-source",
    valid: true,
    variables,
  });

  async function stageItemAndPreviewUnresolved(
    user: ReturnType<typeof userEvent.setup>,
    item: ReturnType<typeof mkItemWithVars>,
    unresolvedVariables: string[],
  ) {
    mockListCatalogItems.mockResolvedValue({ items: [item], operatorNamespace: "varroa-system" });
    mockPreviewComposedBundle.mockResolvedValue({
      jenkinsYaml: "",
      pluginsYaml: "",
      itemsYaml: "items:\n- name: templated-job\n",
      rbacYaml: "",
      missing: [],
      drifted: [],
      warnings: [],
      unresolvedVariables,
    });
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("Compose new"));
    await user.click(screen.getByText(/Add catalog item/));
    await user.click(await screen.findByText(item.displayName));
    await user.click(screen.getByRole("button", { name: /preview merged jcasc/i }));
    await waitFor(() => {
      expect(screen.getByText("Unresolved variables (required)")).toBeInTheDocument();
    });
  }

  it("string variable with allowedValues renders a dropdown and writes the selected value", async () => {
    const user = userEvent.setup();
    const item = mkItemWithVars("pt-1", "varroa-system", "My Template", [
      { name: "environment", type: "string", allowedValues: ["dev", "prod"] },
    ]);
    await stageItemAndPreviewUnresolved(user, item, ["environment"]);

    const select = screen.getByDisplayValue("select…") as HTMLSelectElement;
    await user.selectOptions(select, "prod");

    expect(select.value).toBe("prod");
  });

  it("sends the bundle variables with the preview", async () => {
    const user = userEvent.setup();
    const item = mkItemWithVars("pt-1", "varroa-system", "My Template", [
      { name: "environment", type: "string", allowedValues: ["dev", "prod"] },
    ]);
    await stageItemAndPreviewUnresolved(user, item, ["environment"]);
    await user.selectOptions(screen.getByDisplayValue("select…"), "prod");
    await user.click(screen.getByRole("button", { name: /preview merged jcasc/i }));

    await waitFor(() => expect(mockPreviewComposedBundle).toHaveBeenCalledTimes(2));
    expect(mockPreviewComposedBundle.mock.calls[1][2]).toEqual({
      inputs: [{ itemRef: { name: "pt-1", namespace: "varroa-system" } }],
      variables: { environment: "prod" },
    });
  });

  it("leaves an empty variable out of the preview, and keeps it in the create", async () => {
    const user = userEvent.setup();
    const item = mkItemWithVars("pt-1", "varroa-system", "My Template", [
      { name: "plainVar", type: "string" },
      { name: "replicas", type: "number" },
      { name: "region", type: "string" },
    ]);
    await stageItemAndPreviewUnresolved(user, item, ["plainVar", "replicas", "region"]);
    await user.click(screen.getByText(/plainVar/));
    const number = document.querySelector('input[type="number"]') as HTMLInputElement;
    await user.type(number, "3");
    await user.clear(number);
    await user.click(screen.getByRole("button", { name: /preview merged jcasc/i }));

    await waitFor(() => expect(mockPreviewComposedBundle).toHaveBeenCalledTimes(2));
    expect(mockPreviewComposedBundle.mock.calls[1][2].variables).toEqual({});

    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await user.type(screen.getByPlaceholderText("2"), "2");
    await user.type(screen.getByPlaceholderText("4Gi"), "4Gi");
    await user.type(screen.getByPlaceholderText("20Gi"), "20Gi");
    await user.click(screen.getByRole("button", { name: /continue.*advanced options/i }));
    await user.click(await screen.findByRole("button", { name: /continue.*review/i }));
    const deploy = await screen.findByRole("button", { name: /deploy controller/i });
    await waitFor(() => expect(deploy).toBeEnabled());
    await user.click(deploy);
    await waitFor(() => expect(mockCreateController).toHaveBeenCalled());
    expect(mockCreateController.mock.calls[0][2].bundle.variables).toEqual({ plainVar: "", replicas: "" });
  });

  // ---- The blank row of "Bundle variables" ----

  async function typePair(user: ReturnType<typeof userEvent.setup>) {
    mockListCatalogItems.mockResolvedValue({ items: [mkItem("plat-theme", "varroa-system", "Platform Theme")] });
    await openComposePicker(user);
    await user.click(await screen.findByText("Platform Theme"));
    await user.type(screen.getByPlaceholderText("key"), "lc_var");
    await user.type(screen.getByPlaceholderText("value"), "hello");
  }

  const inputValues = (placeholder: string) =>
    screen.getAllByPlaceholderText(placeholder).map((el) => (el as HTMLInputElement).value);

  function expectPairAdded() {
    expect(inputValues("key")).toEqual(["lc_var", ""]);
    expect(inputValues("value")).toEqual(["hello", ""]);
  }

  async function deployFromResources(user: ReturnType<typeof userEvent.setup>) {
    await user.type(screen.getByPlaceholderText("2"), "2");
    await user.type(screen.getByPlaceholderText("4Gi"), "4Gi");
    await user.type(screen.getByPlaceholderText("20Gi"), "20Gi");
    await user.click(screen.getByRole("button", { name: /continue.*advanced options/i }));
    await user.click(await screen.findByRole("button", { name: /continue.*review/i }));
    const deploy = await screen.findByRole("button", { name: /deploy controller/i });
    await waitFor(() => expect(deploy).toBeEnabled());
    await user.click(deploy);
    await waitFor(() => expect(mockCreateController).toHaveBeenCalled());
  }

  it.each(["key", "value"])("Enter in the %s field of the blank row adds the pair", async (field) => {
    const user = userEvent.setup();
    await typePair(user);
    await user.type(screen.getByPlaceholderText(field), "{Enter}");

    expectPairAdded();
    // The focus is in the blank key field, ready for the next pair.
    expect(screen.getAllByPlaceholderText("key")[1]).toHaveFocus();
  });

  it.each(["key", "value"])("Enter of an input method editor in the %s field adds nothing", async (field) => {
    const user = userEvent.setup();
    await typePair(user);
    fireEvent.keyDown(screen.getByPlaceholderText(field), { key: "Enter", isComposing: true });

    expect(inputValues("key")).toEqual(["lc_var"]);
    expect(inputValues("value")).toEqual(["hello"]);
  });

  it("the + button of the blank row adds the pair, and needs a key", async () => {
    const user = userEvent.setup();
    await typePair(user);
    await user.click(screen.getByRole("button", { name: "Add variable" }));

    expectPairAdded();
    expect(screen.getByRole("button", { name: "Add variable" })).toBeDisabled();
  });

  it("Enter with no key adds no variable and keeps the value", async () => {
    const user = userEvent.setup();
    await openComposePicker(user);
    await user.type(screen.getByPlaceholderText("value"), "hello{Enter}");

    expect(inputValues("key")).toEqual([""]);
    expect(inputValues("value")).toEqual(["hello"]);
  });

  it("sends a pair that was typed without Enter with the preview and the create", async () => {
    const user = userEvent.setup();
    await typePair(user);
    await user.click(screen.getByRole("button", { name: /preview merged jcasc/i }));

    await waitFor(() => expect(mockPreviewComposedBundle).toHaveBeenCalledTimes(1));
    expect(mockPreviewComposedBundle.mock.calls[0][2].variables).toEqual({ lc_var: "hello" });
    expectPairAdded();

    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await deployFromResources(user);
    expect(mockCreateController.mock.calls[0][2].bundle.variables).toEqual({ lc_var: "hello" });
  });

  it.each([
    ["Continue", /continue.*resources/i],
    ["the step link", /^3/],
  ])("%s takes a pair that was typed without Enter into the create", async (_name, button) => {
    const user = userEvent.setup();
    await typePair(user);
    await user.click(screen.getByRole("button", { name: button }));
    // Back adds no pair, so the list shows what the transition itself added.
    await user.click(screen.getByRole("button", { name: /back$/i }));
    expectPairAdded();

    await user.click(screen.getByRole("button", { name: button }));
    await deployFromResources(user);

    expect(mockPreviewComposedBundle).not.toHaveBeenCalled();
    expect(mockCreateController.mock.calls[0][2].bundle.variables).toEqual({ lc_var: "hello" });
  });

  // ---- The keys of the listed variable rows ----

  async function addTwoVariables(user: ReturnType<typeof userEvent.setup>) {
    mockListCatalogItems.mockResolvedValue({ items: [mkItem("plat-theme", "varroa-system", "Platform Theme")] });
    await openComposePicker(user);
    await user.click(await screen.findByText("Platform Theme"));
    for (const [i, [key, value]] of [["region", "eu"], ["region2", "us"]].entries()) {
      await user.type(screen.getAllByPlaceholderText("key")[i], key);
      await user.type(screen.getAllByPlaceholderText("value")[i], `${value}{Enter}`);
    }
  }

  function expectVariablesBlocked(blocked: boolean) {
    for (const name of [/preview merged jcasc/i, /continue.*resources/i, /^3/]) {
      const button = screen.getByRole("button", { name });
      if (blocked) expect(button).toBeDisabled();
      else expect(button).toBeEnabled();
    }
  }

  it("keeps both rows while an edited key equals another key, and sends both variables", async () => {
    const user = userEvent.setup();
    await addTwoVariables(user);
    const key = screen.getAllByPlaceholderText("key")[1];
    await user.type(key, "{Backspace}");

    expect(inputValues("key")).toEqual(["region", "region", ""]);
    expect(inputValues("value")).toEqual(["eu", "us", ""]);
    expect(screen.getByRole("alert")).toHaveTextContent('"region" is already set.');
    expect(key).toBeInvalid();
    expectVariablesBlocked(true);

    // A space at the end makes no other key, because the server trims it.
    await user.keyboard(" ");
    expectVariablesBlocked(true);

    // The same field keeps the focus, so the person types on.
    await user.keyboard("{Backspace}_b");
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(key).toBeValid();
    expectVariablesBlocked(false);

    await user.click(screen.getByRole("button", { name: /preview merged jcasc/i }));
    await waitFor(() => expect(mockPreviewComposedBundle).toHaveBeenCalledTimes(1));
    expect(mockPreviewComposedBundle.mock.calls[0][2].variables).toEqual({ region: "eu", region_b: "us" });

    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await deployFromResources(user);
    expect(mockCreateController.mock.calls[0][2].bundle.variables).toEqual({ region: "eu", region_b: "us" });
  });

  it("asks for the key of a listed row with no key, and the remove button clears the message", async () => {
    const user = userEvent.setup();
    await addTwoVariables(user);
    await user.clear(screen.getAllByPlaceholderText("key")[0]);

    expect(inputValues("key")).toEqual(["", "region2", ""]);
    expect(screen.getByRole("alert")).toHaveTextContent("A variable has no key.");
    expectVariablesBlocked(true);

    await user.click(screen.getAllByRole("button", { name: "\u2715" }).slice(-2)[0]);
    expect(inputValues("key")).toEqual(["region2", ""]);
    expect(inputValues("value")).toEqual(["us", ""]);
    expectVariablesBlocked(false);
  });

  it("the blank row does not replace the value of a listed key", async () => {
    const user = userEvent.setup();
    await addTwoVariables(user);
    await user.type(screen.getAllByPlaceholderText("key")[2], "region");

    expect(screen.getByRole("alert")).toHaveTextContent('"region" is already set.');
    expectVariablesBlocked(true);

    await user.type(screen.getAllByPlaceholderText("value")[2], "ap{Enter}");
    expect(inputValues("key")).toEqual(["region", "region2", "region", ""]);
    expect(inputValues("value")).toEqual(["eu", "us", "ap", ""]);
    expectVariablesBlocked(true);
  });

  it("Enter on a remove button removes one row and moves the focus to the blank key field", async () => {
    const user = userEvent.setup();
    await addTwoVariables(user);
    screen.getAllByRole("button", { name: "\u2715" }).slice(-2)[0].focus();
    await user.keyboard("{Enter}");
    expect(screen.getAllByPlaceholderText("key")[1]).toHaveFocus();

    await user.keyboard("{Enter}");
    expect(inputValues("key")).toEqual(["region2", ""]);
    expect(inputValues("value")).toEqual(["us", ""]);
  });

  it.each([
    ["boolean", undefined, 'input[type="checkbox"]'],
    ["credentials", undefined, 'input[placeholder="Jenkins credentials ID"]'],
    ["string", ["old-id", "current-id"], "span > select"],
    ["number", undefined, 'input[type="number"]'],
  ])("the unresolved %s field takes no input while two rows hold its key", async (type, allowedValues, selector) => {
    const user = userEvent.setup();
    const item = mkItemWithVars("pt-1", "varroa-system", "My Template", [{ name: "target", type, allowedValues }]);
    await stageItemAndPreviewUnresolved(user, item, ["target"]);
    for (const [i, [key, value]] of [["target2", "old-id"], ["target", "current-id"]].entries()) {
      await user.type(screen.getAllByPlaceholderText("key")[i], key);
      await user.type(screen.getAllByPlaceholderText("value")[i], `${value}{Enter}`);
    }
    const field = document.querySelector(selector);
    expect(field).toBeEnabled();

    await user.type(screen.getAllByPlaceholderText("key")[0], "{Backspace}");
    expect(field).toBeDisabled();
    expect(field).toHaveAttribute("title", screen.getByRole("alert").textContent);

    await user.type(screen.getAllByPlaceholderText("key")[0], "3");
    expect(field).toBeEnabled();
    expect(inputValues("value")).toEqual(["old-id", "current-id", ""]);
  });

  it("number variable renders a number input and writes the typed value", async () => {
    const user = userEvent.setup();
    const item = mkItemWithVars("pt-1", "varroa-system", "My Template", [
      { name: "replicas", type: "number" },
    ]);
    await stageItemAndPreviewUnresolved(user, item, ["replicas"]);

    const input = document.querySelector('input[type="number"]') as HTMLInputElement;
    expect(input).toBeInTheDocument();
    await user.type(input, "3");

    expect(input.value).toBe("3");
  });

  it("boolean variable renders a checkbox and writes true/false strings", async () => {
    const user = userEvent.setup();
    const item = mkItemWithVars("pt-1", "varroa-system", "My Template", [
      { name: "enableFeature", type: "boolean" },
    ]);
    await stageItemAndPreviewUnresolved(user, item, ["enableFeature"]);

    const checkbox = screen.getByRole("checkbox");
    expect(checkbox).not.toBeChecked();
    await user.click(checkbox);
    expect(checkbox).toBeChecked();
  });

  it("credentials variable renders a labeled text input", async () => {
    const user = userEvent.setup();
    const item = mkItemWithVars("pt-1", "varroa-system", "My Template", [
      { name: "deployKey", type: "credentials" },
    ]);
    await stageItemAndPreviewUnresolved(user, item, ["deployKey"]);

    const input = screen.getByPlaceholderText("Jenkins credentials ID");
    expect(input).toBeInTheDocument();
    await user.type(input, "github-deploy-key");
    expect((input as HTMLInputElement).value).toBe("github-deploy-key");
  });

  it("a string variable with no allowedValues falls back to the existing raw editor", async () => {
    const user = userEvent.setup();
    const item = mkItemWithVars("pt-1", "varroa-system", "My Template", [
      { name: "plainVar", type: "string" },
    ]);
    await stageItemAndPreviewUnresolved(user, item, ["plainVar"]);

    expect(screen.getByText(/plainVar/)).toBeInTheDocument();
    expect(screen.queryByRole("checkbox")).not.toBeInTheDocument();
    expect(document.querySelector('input[type="number"]')).not.toBeInTheDocument();
  });

  it("an unmatched variable falls back to the existing raw key/value row", async () => {
    const user = userEvent.setup();
    const item = mkItemWithVars("pt-1", "varroa-system", "My Template", []);
    await stageItemAndPreviewUnresolved(user, item, ["undeclaredVar"]);

    const pill = screen.getByText(/undeclaredVar/);
    expect(pill).toBeInTheDocument();
    await userEvent.setup().click(pill);
    // Clicking seeds a blank row in the generic "Bundle variables" editor.
    await waitFor(() => {
      expect(screen.getAllByPlaceholderText("key").length).toBeGreaterThan(1);
    });
  });

  // ---- Mite image / pull policy controls (add-mite-image-controls #376) ----

  async function navigateToAdvancedOptions(user: ReturnType<typeof userEvent.setup>) {
    render(<ControllerWizard />);
    await waitFor(() => {
      expect(screen.queryByText("Loading configuration...")).not.toBeInTheDocument();
    });
    await user.type(screen.getByPlaceholderText("tenant-web-builds"), "my-ctrl");
    await user.click(screen.getByRole("button", { name: /continue.*bundle/i }));
    await user.click(screen.getByText("None"));
    await user.click(screen.getByRole("button", { name: /continue.*resources/i }));
    await user.type(screen.getByPlaceholderText("2"), "2");
    await user.type(screen.getByPlaceholderText("4Gi"), "4Gi");
    await user.type(screen.getByPlaceholderText("20Gi"), "20Gi");
    await user.click(screen.getByRole("button", { name: /continue.*advanced options/i }));
  }

  async function previewBadStatefulSet(user: ReturnType<typeof userEvent.setup>) {
    await navigateToAdvancedOptions(user);
    const sts = await screen.findByLabelText("StatefulSet overlay YAML");
    fireEvent.change(sts, { target: { value: "spec: [" } });
    await user.click(screen.getByRole("button", { name: /preview merge/i }));
    return sts;
  }

  it("shows a 400 preview reason under the overlay field it names", async () => {
    mockPreviewControllerOverlay.mockRejectedValueOnce(
      new ApiError(400, "The request could not be completed.", {
        error: "resourceOverlay.statefulSet: malformed YAML: yaml: line 1: did not find expected key",
      }),
    );
    const user = userEvent.setup();
    const sts = await previewBadStatefulSet(user);

    const reason = await screen.findByText(/malformed YAML: yaml: line 1: did not find expected key/);
    expect(sts.parentElement).toContainElement(reason);
    expect(screen.queryByText("The request could not be completed.")).not.toBeInTheDocument();
    expect(screen.queryByText(/resourceOverlay\.statefulSet/)).not.toBeInTheDocument();
  });

  it("shows the server text when a 400 preview names no overlay field", async () => {
    mockPreviewControllerOverlay.mockRejectedValueOnce(
      new ApiError(400, "The request could not be completed.", {
        error: "invalid body: json: cannot unmarshal string into Go struct field previewRequest.podOverrides.env of type []v1.EnvVar",
      }),
    );
    const user = userEvent.setup();
    await previewBadStatefulSet(user);

    expect(await screen.findByText(/invalid body: json: cannot unmarshal/)).toBeInTheDocument();
    expect(screen.queryByText("The request could not be completed.")).not.toBeInTheDocument();
  });

  it("populates miteSpec.image when miteImage is set and omits imagePullPolicy when unset", async () => {
    class MockEventSource {
      onmessage: ((e: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      close = vi.fn();
      constructor(public url: string) {}
    }
    vi.stubGlobal("EventSource", MockEventSource);

    const user = userEvent.setup();
    await navigateToAdvancedOptions(user);

    await user.type(screen.getByPlaceholderText("image (optional)"), "ghcr.io/varroaci/varroa-jenkins:v2");
    await user.click(screen.getByRole("button", { name: /continue.*review/i }));
    await waitFor(() => {
      expect(screen.getAllByText("Review & deploy").length).toBeGreaterThan(0);
    });
    await user.click(screen.getByRole("button", { name: /deploy controller/i }));
    await waitFor(() => {
      expect(mockCreateController).toHaveBeenCalled();
    });

    const [, , body] = mockCreateController.mock.calls[0] as [string, string, { spec?: { miteSpec?: Record<string, unknown> } }];
    expect(body.spec?.miteSpec).toBeDefined();
    expect(body.spec!.miteSpec!.image).toBe("ghcr.io/varroaci/varroa-jenkins:v2");
    expect(body.spec!.miteSpec!.imagePullPolicy).toBeUndefined();
    expect(body.spec!.miteSpec!.resources).toBeUndefined();

    vi.unstubAllGlobals();
  });

  it("populates miteSpec.imagePullPolicy when set and omits image when unset", async () => {
    class MockEventSource {
      onmessage: ((e: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      close = vi.fn();
      constructor(public url: string) {}
    }
    vi.stubGlobal("EventSource", MockEventSource);

    const user = userEvent.setup();
    await navigateToAdvancedOptions(user);

    await user.selectOptions(
      screen.getByDisplayValue("Unset (default)"),
      "Always",
    );
    await user.click(screen.getByRole("button", { name: /continue.*review/i }));
    await waitFor(() => {
      expect(screen.getAllByText("Review & deploy").length).toBeGreaterThan(0);
    });
    await user.click(screen.getByRole("button", { name: /deploy controller/i }));
    await waitFor(() => {
      expect(mockCreateController).toHaveBeenCalled();
    });

    const [, , body] = mockCreateController.mock.calls[0] as [string, string, { spec?: { miteSpec?: Record<string, unknown> } }];
    expect(body.spec?.miteSpec).toBeDefined();
    expect(body.spec!.miteSpec!.imagePullPolicy).toBe("Always");
    expect(body.spec!.miteSpec!.image).toBeUndefined();
    expect(body.spec!.miteSpec!.resources).toBeUndefined();

    vi.unstubAllGlobals();
  });

  it("merges all 4 mite fields into a single miteSpec object", async () => {
    class MockEventSource {
      onmessage: ((e: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      close = vi.fn();
      constructor(public url: string) {}
    }
    vi.stubGlobal("EventSource", MockEventSource);

    const user = userEvent.setup();
    await navigateToAdvancedOptions(user);

    await user.type(screen.getByPlaceholderText("image (optional)"), "ghcr.io/varroaci/varroa-jenkins:v3");
    await user.selectOptions(
      screen.getByDisplayValue("Unset (default)"),
      "Never",
    );
    await user.type(screen.getByPlaceholderText("cpu"), "250m");
    await user.type(screen.getByPlaceholderText("memory"), "512Mi");

    await user.click(screen.getByRole("button", { name: /continue.*review/i }));
    await waitFor(() => {
      expect(screen.getAllByText("Review & deploy").length).toBeGreaterThan(0);
    });
    await user.click(screen.getByRole("button", { name: /deploy controller/i }));
    await waitFor(() => {
      expect(mockCreateController).toHaveBeenCalled();
    });

    const [, , body] = mockCreateController.mock.calls[0] as [string, string, { spec?: { miteSpec?: Record<string, unknown> } }];
    expect(body.spec?.miteSpec).toBeDefined();
    expect(body.spec!.miteSpec!.image).toBe("ghcr.io/varroaci/varroa-jenkins:v3");
    expect(body.spec!.miteSpec!.imagePullPolicy).toBe("Never");
    expect(body.spec!.miteSpec!.resources).toEqual({
      requests: { cpu: "250m", memory: "512Mi" },
    });

    vi.unstubAllGlobals();
  });

  it("omits image and imagePullPolicy from payload when both are left unset", async () => {
    class MockEventSource {
      onmessage: ((e: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      close = vi.fn();
      constructor(public url: string) {}
    }
    vi.stubGlobal("EventSource", MockEventSource);

    const user = userEvent.setup();
    await navigateToAdvancedOptions(user);

    // Leave miteImage and miteImagePullPolicy at their default empty values.
    // Only set mite CPU to ensure miteSpec appears but without image keys.
    await user.type(screen.getByPlaceholderText("cpu"), "100m");

    await user.click(screen.getByRole("button", { name: /continue.*review/i }));
    await waitFor(() => {
      expect(screen.getAllByText("Review & deploy").length).toBeGreaterThan(0);
    });
    await user.click(screen.getByRole("button", { name: /deploy controller/i }));
    await waitFor(() => {
      expect(mockCreateController).toHaveBeenCalled();
    });

    const [, , body] = mockCreateController.mock.calls[0] as [string, string, { spec?: { miteSpec?: Record<string, unknown> } }];
    expect(body.spec?.miteSpec).toBeDefined();
    expect(body.spec!.miteSpec!.resources).toBeDefined(); // cpu set
    expect(body.spec!.miteSpec!.image).toBeUndefined();
    expect(body.spec!.miteSpec!.imagePullPolicy).toBeUndefined();

    vi.unstubAllGlobals();
  });

  it("omits miteSpec entirely when no mite fields are set", async () => {
    class MockEventSource {
      onmessage: ((e: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      close = vi.fn();
      constructor(public url: string) {}
    }
    vi.stubGlobal("EventSource", MockEventSource);

    const user = userEvent.setup();
    await navigateToAdvancedOptions(user);

    await user.click(screen.getByRole("button", { name: /continue.*review/i }));
    await waitFor(() => {
      expect(screen.getAllByText("Review & deploy").length).toBeGreaterThan(0);
    });
    await user.click(screen.getByRole("button", { name: /deploy controller/i }));
    await waitFor(() => {
      expect(mockCreateController).toHaveBeenCalled();
    });

    const [, , body] = mockCreateController.mock.calls[0] as [string, string, { spec?: { miteSpec?: unknown } }];
    expect(body.spec?.miteSpec).toBeUndefined();

    vi.unstubAllGlobals();
  });
});
