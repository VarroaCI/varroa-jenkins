import { describe, it, expect, vi, beforeEach } from "vitest";
import { screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { renderWithProviders } from "../test/render-utils";
import { stubVirtualViewport } from "../test/virtualViewport";
import Controllers from "./Controllers";

const mockNavigate = vi.fn();
vi.mock("react-router-dom", async () => {
  const actual = await vi.importActual("react-router-dom");
  return { ...actual, useNavigate: () => mockNavigate };
});

const mockPreviewBroodOperation = vi.fn();
const mockCreateBroodOperation = vi.fn();
vi.mock("../api/client", () => ({
  listClusters: vi.fn(),
  getProvisioningConfig: vi.fn(() => Promise.resolve({ versions: [] })),
  previewBroodOperation: (...args: unknown[]) => mockPreviewBroodOperation(...args),
  createBroodOperation: (...args: unknown[]) => mockCreateBroodOperation(...args),
}));

const mockUseControllers = vi.fn();
const mockFanoutFailures = vi.fn((): { name: string; ok: boolean; error?: string }[] => []);
vi.mock("../hooks/useControllers", () => ({
  useControllers: () => mockUseControllers(),
  useControllerFanoutFailures: () => ({ data: mockFanoutFailures() }),
}));

vi.mock("../context/AuthContext", () => ({
  useAuth: () => ({
    permissions: {
      global: {
        controllers: { create: true, delete: true, get: true, list: true, update: true, manage: true },
      },
      scopes: [],
    },
  }),
  AuthProvider: ({ children }: { children: React.ReactNode }) => children,
}));

const ctrlFixture = (name: string, overrides?: Record<string, unknown>) => ({
  name,
  namespace: "default",
  cluster: "core",
  phase: "Running",
  endpoint: `https://${name}.example.com`,
  miteConnected: true,
  ...overrides,
});

function renderPage() {
  return renderWithProviders(<Controllers />);
}

describe("Controllers", () => {
  stubVirtualViewport();

  beforeEach(() => {
    vi.clearAllMocks();
    mockUseControllers.mockReturnValue({ data: [], isLoading: false, error: null, refetch: vi.fn() });
    mockFanoutFailures.mockReturnValue([]);
  });

  it("names a member cluster whose controllers did not arrive", () => {
    mockFanoutFailures.mockReturnValue([{ name: "member-b", ok: false, error: "list too large" }]);
    renderPage();
    expect(
      screen.getByRole("status"),
    ).toBeInTheDocument();
  });

  it("renders the page heading without a description", () => {
    renderPage();
    expect(screen.getByText("Controllers")).toBeInTheDocument();
    expect(screen.queryByText(/varroa.dev\/v1alpha1 · Controller/)).not.toBeInTheDocument();
  });

  it("renders the New controller button with correct link", () => {
    renderPage();
    const newBtn = screen.getByText("＋ New controller");
    expect(newBtn).toBeInTheDocument();
    expect(newBtn.closest("a")).toHaveAttribute("href", "/controllers/create");
  });

  it('shows "No controllers found" when there are no controllers', () => {
    renderPage();
    expect(screen.getByText("No controllers found.")).toBeInTheDocument();
  });

  describe("Run operation flow", () => {
    it("selecting a controller in the picker shows the brood bar and opens the modal", async () => {
      const user = userEvent.setup();
      mockUseControllers.mockReturnValue({
        data: [ctrlFixture("ctrl-a"), ctrlFixture("ctrl-b")],
        isLoading: false,
        error: null,
        refetch: vi.fn(),
      });
      renderPage();

      const checkboxes = screen.getAllByRole("checkbox");
      await user.click(checkboxes[1]);

      expect(screen.getByText("Run operation…")).toBeInTheDocument();
      await user.click(screen.getByText("Run operation…"));
      expect(screen.getByText("Run brood operation")).toBeInTheDocument();
    });

    it("creates the run and navigates to its detail page", async () => {
      const user = userEvent.setup();
      mockUseControllers.mockReturnValue({
        data: [ctrlFixture("ctrl-a"), ctrlFixture("ctrl-b")],
        isLoading: false,
        error: null,
        refetch: vi.fn(),
      });
      mockCreateBroodOperation.mockResolvedValue({ name: "broodop-reconcile-x1", namespace: "default" });
      renderPage();

      const checkboxes = screen.getAllByRole("checkbox");
      await user.click(checkboxes[1]);
      await user.click(checkboxes[2]);
      await user.click(screen.getByText("Run operation…"));
      await user.click(screen.getByText("Create and run"));

      expect(mockCreateBroodOperation).toHaveBeenCalledTimes(1);
      expect(mockNavigate).toHaveBeenCalledWith("/brood-operations/default/broodop-reconcile-x1");
      // Modal closes and selection clears.
      expect(screen.queryByText("Run brood operation")).not.toBeInTheDocument();
      expect(screen.queryByText("Run operation…")).not.toBeInTheDocument();
    });

    it("clearing the selection hides the brood bar", async () => {
      const user = userEvent.setup();
      mockUseControllers.mockReturnValue({
        data: [ctrlFixture("ctrl-a")],
        isLoading: false,
        error: null,
        refetch: vi.fn(),
      });
      renderPage();

      await user.click(screen.getAllByRole("checkbox")[1]);
      expect(screen.getByText("Run operation…")).toBeInTheDocument();

      await user.click(screen.getByText("Clear"));
      expect(screen.queryByText("Run operation…")).not.toBeInTheDocument();
    });
  });
});
