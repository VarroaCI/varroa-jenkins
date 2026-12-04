import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, fireEvent } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Routes, Route, useNavigate } from "react-router-dom";
import { ControllerDetailRoute } from "./ControllerDetail";

// The route wrapper keys the page by controller. Two controllers in one router
// must not share page-local state: an open power-off confirm stays on A.

const controllers: Record<string, Record<string, unknown>> = {
  a: { name: "a", namespace: "ns", cluster: "core", phase: "Connected", endpoint: "https://a.example.com", version: "2.541", miteConnected: true, powerState: "Running", composedBundleRef: null },
  b: { name: "b", namespace: "ns", cluster: "core", phase: "Connected", endpoint: "https://b.example.com", version: "2.541", miteConnected: true, powerState: "Running", composedBundleRef: null },
};

const mockUseController = vi.fn();
vi.mock("../hooks/useControllers", () => ({
  useController: (_cluster: string, _ns: string, name: string) => mockUseController(name),
}));

vi.mock("../hooks/useClusters", () => ({
  useClusters: () => ({ data: [{ name: "core", core: true, healthy: true, lastHeartbeat: "2025-01-01T00:00:00Z", operatorVersion: "1.0", k8sVersion: "1.28", controllerCount: 2, connectedCount: 2 }], isLoading: false, isError: false }),
  coreOf: (c: unknown[]) => c?.find((c2: any) => c2.core),
  clusterQuery: (c: string) => (c && c !== "core" ? `?cluster=${c}` : ""),
}));

vi.mock("../hooks/useCatalog", () => ({
  useComposedBundles: () => ({ data: { items: [] }, isLoading: false, error: null }),
}));

vi.mock("../hooks/useEventStream", () => ({
  useEventStream: () => ({ lastEvent: null, readyState: "closed", error: null }),
}));

vi.mock("../context/AuthContext", () => ({
  useAuth: () => ({ permissions: { global: {}, scopes: [] } }),
}));

vi.mock("../hooks/usePermissions", () => ({
  usePermissions: () => ({ data: { global: {}, scopes: [] } }),
  canDoInNamespace: () => true,
  canDoAnywhere: () => true,
}));

const mockToast = vi.fn();
vi.mock("../components/Toast", () => ({
  useToast: () => ({ toast: mockToast }),
}));

vi.mock("../components/BundleSelector", () => ({
  BundleSelector: () => null,
  BundleHealthBadge: () => null,
}));

vi.mock("../api/client", async () => {
  const actual = await vi.importActual<typeof import("../api/client")>("../api/client");
  return {
    ...actual,
    getProvisioningConfig: vi.fn(() => Promise.resolve({ versions: [] })),
    getVersionProfiles: vi.fn(() => Promise.resolve([])),
  };
});

function NavigateToB() {
  const navigate = useNavigate();
  return <button onClick={() => navigate("/controllers/core/ns/b")}>go to b</button>;
}

describe("ControllerDetailRoute", () => {
  beforeEach(() => {
    mockUseController.mockReset();
    mockUseController.mockImplementation((name: string) => ({
      data: controllers[name],
      isLoading: false,
      error: null,
    }));
    mockToast.mockReset();
  });

  it("shows no power-off confirm on controller B after A's confirm was open", async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={["/controllers/core/ns/a"]}>
          <NavigateToB />
          <Routes>
            <Route path="controllers/:cluster/:namespace/:name" element={<ControllerDetailRoute />} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: /more actions/i }));
    await user.click(screen.getByRole("menuitem", { name: /^power off stops/i }));
    expect(screen.getByText(/Yes, power off/)).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "go to b" }));

    expect(await screen.findByText("https://b.example.com", { exact: false })).toBeInTheDocument();
    expect(screen.queryByText(/Yes, power off/)).not.toBeInTheDocument();
  });
});
