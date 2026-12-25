import { describe, it, expect, vi, beforeEach } from "vitest";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { renderWithProviders } from "../test/render-utils";
import { ApiError } from "../hooks/useApi";
import CatalogSources from "./CatalogSources";

// Mock react-router-dom's Link since CatalogSources uses it implicitly
// (none used directly, but Toast or other components might)

const mockCreateCatalogSource = vi.fn();
const mockUpdateCatalogSource = vi.fn();
const mockDeleteCatalogSource = vi.fn();
const mockSyncCatalogSource = vi.fn();
const mockGetCatalogSourceWebhook = vi.fn();
vi.mock("../api/client", () => ({
  listClusters: () => Promise.resolve([{ name: "core", core: true, healthy: true, state: "active" }]),
  createCatalogSource: (...args: unknown[]) => mockCreateCatalogSource(...args),
  updateCatalogSource: (...args: unknown[]) => mockUpdateCatalogSource(...args),
  deleteCatalogSource: (...args: unknown[]) => mockDeleteCatalogSource(...args),
  syncCatalogSource: (...args: unknown[]) => mockSyncCatalogSource(...args),
  getCatalogSourceWebhook: (...args: unknown[]) => mockGetCatalogSourceWebhook(...args),
}));

const mockUseCatalogSources = vi.fn();
vi.mock("../hooks/useCatalog", () => ({
  useCatalogSources: () => mockUseCatalogSources(),
}));

// Mock only the data-fetching hook; canDoGlobal/canDoInNamespace stay the
// real implementations so the namespace-scoping tests below exercise actual
// capability logic, not a stub.
const mockUsePermissions = vi.fn();
vi.mock("../hooks/usePermissions", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../hooks/usePermissions")>();
  return {
    ...actual,
    usePermissions: () => mockUsePermissions(),
  };
});

const GLOBAL_ALL_PERMS = {
  global: {
    catalogsources: { create: true, update: true, delete: true, get: true, list: true },
  },
  scopes: [],
};

// Mock useToast to avoid side effects, keep ToastProvider for renderWithProviders
const { mockToast } = vi.hoisted(() => ({ mockToast: vi.fn() }));
vi.mock("../components/Toast", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../components/Toast")>();
  return {
    ...actual,
    useToast: () => ({ toast: mockToast }),
  };
});

const sourceFixture = (name: string, overrides?: Record<string, unknown>) => ({
  apiVersion: "varroa.dev/v1alpha1",
  kind: "CatalogSource",
  metadata: { name, namespace: "default", creationTimestamp: new Date().toISOString() },
  spec: {
    repoURL: `https://github.com/example/${name}`,
    revision: "main",
    path: "/",
    syncIntervalSeconds: 300,
    trusted: false,
    ...(overrides?.spec as Record<string, unknown> ?? {}),
  },
  status: {
    phase: "Ready",
    itemCount: 5,
    ...(overrides?.status as Record<string, unknown> ?? {}),
  },
});

function renderPage() {
  return renderWithProviders(<CatalogSources />);
}

describe("CatalogSources", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockUsePermissions.mockReturnValue({ data: GLOBAL_ALL_PERMS });
  });

  describe("Loading state", () => {
    it("shows a loading banner when sources are loading", () => {
      mockUseCatalogSources.mockReturnValue({ data: null, isLoading: true, error: null });
      renderPage();
      expect(screen.getByText("Loading catalog sources...")).toBeInTheDocument();
    });
  });

  describe("Error state", () => {
    it("shows an error banner when loading fails", () => {
      mockUseCatalogSources.mockReturnValue({
        data: null,
        isLoading: false,
        error: { message: "Failed to fetch sources" },
      });
      renderPage();
      expect(screen.getByText(/Failed to load: Failed to fetch sources/)).toBeInTheDocument();
    });
  });

  describe("Empty state", () => {
    it('shows "No catalog sources" when empty', () => {
      mockUseCatalogSources.mockReturnValue({
        data: { items: [] },
        isLoading: false,
        error: null,
      });
      renderPage();
      expect(
        screen.getByText(/No catalog sources/),
      ).toBeInTheDocument();
    });
  });

  describe("Happy path", () => {
    it("renders the page heading and description", () => {
      mockUseCatalogSources.mockReturnValue({
        data: { items: [] },
        isLoading: false,
        error: null,
      });
      renderPage();
      expect(screen.getByText("Catalog Sources")).toBeInTheDocument();
      expect(
        screen.getByText(/Git repositories and OCI artifacts that hold catalog items/),
      ).toBeInTheDocument();
    });

    it('shows "New Source" button when user has create permission', () => {
      mockUseCatalogSources.mockReturnValue({
        data: { items: [] },
        isLoading: false,
        error: null,
      });
      renderPage();
      expect(screen.getByText("+ New source")).toBeInTheDocument();
    });

    it("renders a table of catalog sources with all columns", () => {
      mockUseCatalogSources.mockReturnValue({
        data: {
          items: [
            sourceFixture("source-a"),
            sourceFixture("source-b", {
              spec: { repoURL: "https://github.com/example/source-b", revision: "develop", trusted: true },
              status: { phase: "Syncing", itemCount: 3 },
            }),
          ],
        },
        isLoading: false,
        error: null,
      });
      renderPage();

      expect(screen.getByText("source-a")).toBeInTheDocument();
      expect(screen.getByText("source-b")).toBeInTheDocument();
      expect(screen.getByText("https://github.com/example/source-a")).toBeInTheDocument();
      expect(screen.getByText("https://github.com/example/source-b")).toBeInTheDocument();
      expect(screen.getByText("develop")).toBeInTheDocument();
      expect(screen.getByText("Ready")).toBeInTheDocument();
      expect(screen.getByText("Syncing")).toBeInTheDocument();
    });

    it("shows trusted/not-trusted indicators", () => {
      mockUseCatalogSources.mockReturnValue({
        data: {
          items: [
            sourceFixture("trusted-source", { spec: { trusted: true } }),
            sourceFixture("untrusted-source"),
          ],
        },
        isLoading: false,
        error: null,
      });
      renderPage();

      const yesLabels = screen.getAllByText("Yes");
      expect(yesLabels.length).toBeGreaterThanOrEqual(1);
      const noLabels = screen.getAllByText("No");
      expect(noLabels.length).toBeGreaterThanOrEqual(1);
    });

    it("shows Sync, Edit, and Delete buttons per source", () => {
      mockUseCatalogSources.mockReturnValue({
        data: { items: [sourceFixture("source-a")] },
        isLoading: false,
        error: null,
      });
      renderPage();

      expect(screen.getByText("Sync")).toBeInTheDocument();
      expect(screen.getByText("Edit")).toBeInTheDocument();
      expect(screen.getByText("Delete")).toBeInTheDocument();
    });
  });

  describe("Sync message", () => {
    function renderSource(status: Record<string, unknown>) {
      mockUseCatalogSources.mockReturnValue({
        data: { items: [sourceFixture("my-catalog", { status })] },
        isLoading: false,
        error: null,
      });
      renderPage();
      return screen.getByText("my-catalog").closest("div") as HTMLElement;
    }

    it("a source in Error shows the cause in its row", () => {
      const message = 'parse catalog index: item "theme": unknown type "jcacs"';
      const row = renderSource({ phase: "Error", message });
      expect(within(row).getByText("Error")).toBeInTheDocument();
      expect(within(row).getByText(message)).toBeInTheDocument();
    });

    it("a Ready source shows the warnings of the last sync", () => {
      const message = "item a is owned by another source; skipped; item b is owned by another source; skipped";
      const row = renderSource({ phase: "Ready", message });
      expect(within(row).getByText(`Warning: ${message}`)).toBeInTheDocument();
    });

    it("a source in Syncing shows the message of the last sync", () => {
      const row = renderSource({ phase: "Syncing", message: "git fetch failed" });
      expect(within(row).getByText("Last sync: git fetch failed")).toBeInTheDocument();
    });

    it("a source with no message shows no sync message", () => {
      const row = renderSource({ phase: "Ready", message: "" });
      expect(within(row).queryByText(/Warning:|Last sync:/)).not.toBeInTheDocument();
    });

    it("shows markup in the message as text", () => {
      const message = "item <b>x</b> is not valid";
      const row = renderSource({ phase: "Error", message });
      expect(within(row).getByText(message)).toBeInTheDocument();
      expect(row.querySelector("b")).toBeNull();
    });
  });

  describe("Create dialog", () => {
    it("opens the create dialog when clicking 'New Source'", async () => {
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({
        data: { items: [sourceFixture("existing-source")] },
        isLoading: false,
        error: null,
      });
      renderPage();

      await user.click(screen.getByText("+ New source"));

      expect(screen.getByText("New catalog source")).toBeInTheDocument();
      expect(screen.getByPlaceholderText("https://github.com/org/repo")).toBeInTheDocument();
    });

    it("creates a source via API on form submit", async () => {
      mockCreateCatalogSource.mockResolvedValueOnce({});
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({
        data: { items: [] },
        isLoading: false,
        error: null,
      });
      renderPage();

      await user.click(screen.getByText("+ New source"));
      await user.type(screen.getByPlaceholderText("my-catalog"), "my-repo");
      await user.type(
        screen.getByPlaceholderText("https://github.com/org/repo"),
        "https://github.com/my-org/my-repo",
      );
      await user.click(screen.getByRole("button", { name: "Save" }));

      await waitFor(() => {
        expect(mockCreateCatalogSource).toHaveBeenCalledWith(
          "core",
          "varroa-system",
          expect.objectContaining({
            metadata: { name: "my-repo" },
            spec: expect.objectContaining({ repoURL: "https://github.com/my-org/my-repo" }),
          }),
        );
      });
      const body = mockCreateCatalogSource.mock.calls[0][2];
      expect(body.spec).not.toHaveProperty("ociRef");
    });

    it("shows the conflict message on a create over an existing name", async () => {
      mockCreateCatalogSource.mockRejectedValueOnce(new ApiError(409, "x", { error: "already exists" }));
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({
        data: { items: [] },
        isLoading: false,
        error: null,
      });
      renderPage();

      await user.click(screen.getByText("+ New source"));
      await user.type(screen.getByPlaceholderText("my-catalog"), "my-repo");
      await user.type(
        screen.getByPlaceholderText("https://github.com/org/repo"),
        "https://github.com/my-org/my-repo",
      );
      await user.click(screen.getByRole("button", { name: "Save" }));

      await waitFor(() => {
        expect(mockToast).toHaveBeenCalledWith("A catalog source with this name already exists.");
      });
    });

    it("disables Save until the active kind's location and a valid name are set", async () => {
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({ data: { items: [] }, isLoading: false, error: null });
      renderPage();

      await user.click(screen.getByText("+ New source"));
      const save = screen.getByRole("button", { name: "Save" });
      expect(save).toBeDisabled();

      await user.type(screen.getByPlaceholderText("my-catalog"), "my-repo");
      expect(save).toBeDisabled();

      await user.selectOptions(screen.getByLabelText("Source type"), "oci");
      expect(save).toBeDisabled();

      await user.type(screen.getByPlaceholderText("ghcr.io/org/catalog:v1"), "ghcr.io/org/catalog:v1");
      expect(save).toBeEnabled();

      await user.selectOptions(screen.getByLabelText("Source type"), "git");
      expect(save).toBeDisabled();
    });

    it("rejects the reserved name and an invalid name on create", async () => {
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({ data: { items: [] }, isLoading: false, error: null });
      renderPage();

      await user.click(screen.getByText("+ New source"));
      await user.type(screen.getByPlaceholderText("my-catalog"), "varroa-update-center");
      await user.type(
        screen.getByPlaceholderText("https://github.com/org/repo"),
        "https://github.com/my-org/my-repo",
      );
      expect(screen.getByText("This name is reserved for the operator.")).toBeInTheDocument();
      expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();

      await user.clear(screen.getByPlaceholderText("my-catalog"));
      await user.type(screen.getByPlaceholderText("my-catalog"), "Bad_Name");
      expect(screen.getByText("Use lowercase letters, digits, '-' and '.'")).toBeInTheDocument();
      expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
    });

    it("creates an OCI source with ociRef and no repoURL or revision", async () => {
      mockCreateCatalogSource.mockResolvedValueOnce({});
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({ data: { items: [] }, isLoading: false, error: null });
      renderPage();

      await user.click(screen.getByText("+ New source"));
      await user.type(screen.getByPlaceholderText("my-catalog"), "oci-catalog");
      await user.selectOptions(screen.getByLabelText("Source type"), "oci");
      expect(screen.queryByPlaceholderText("main (default)")).not.toBeInTheDocument();
      await user.type(screen.getByPlaceholderText("ghcr.io/org/catalog:v1"), "ghcr.io/org/catalog:v1");
      await user.click(screen.getByRole("button", { name: "Save" }));

      await waitFor(() => {
        expect(mockCreateCatalogSource).toHaveBeenCalledTimes(1);
      });
      const body = mockCreateCatalogSource.mock.calls[0][2];
      expect(body.metadata).toEqual({ name: "oci-catalog" });
      expect(body.spec).toHaveProperty("ociRef", "ghcr.io/org/catalog:v1");
      expect(body.spec).not.toHaveProperty("repoURL");
      expect(body.spec).not.toHaveProperty("revision");
    });
  });

  describe("Edit dialog", () => {
    it("opens the edit dialog with pre-filled values", async () => {
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({
        data: { items: [sourceFixture("source-a")] },
        isLoading: false,
        error: null,
      });
      renderPage();

      await user.click(screen.getByText("Edit"));

      expect(screen.getByText("Edit catalog source")).toBeInTheDocument();
      const urlInput = screen.getByDisplayValue("https://github.com/example/source-a");
      expect(urlInput).toBeInTheDocument();
    });

    it("updates a source via API on form submit", async () => {
      mockUpdateCatalogSource.mockResolvedValueOnce({});
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({
        data: { items: [sourceFixture("source-a")] },
        isLoading: false,
        error: null,
      });
      renderPage();

      await user.click(screen.getByText("Edit"));
      await user.click(screen.getByRole("button", { name: "Save" }));

      await waitFor(() => {
        expect(mockUpdateCatalogSource).toHaveBeenCalled();
      });
    });
  });

  describe("OCI and reserved sources", () => {
    it("renders the ociRef with an OCI tag when repoURL is empty", () => {
      mockUseCatalogSources.mockReturnValue({
        data: {
          items: [
            sourceFixture("team-data-catalog", {
              spec: { repoURL: undefined, revision: undefined, ociRef: "ghcr.io/example/catalog:v1" },
              status: { observedRevision: "sha256:0123456789abcdef0123" },
            }),
          ],
        },
        isLoading: false,
        error: null,
      });
      renderPage();

      const row = screen.getByText("team-data-catalog").closest("div");
      expect(row).not.toBeNull();
      expect(screen.getByText("ghcr.io/example/catalog:v1")).toBeInTheDocument();
      expect(screen.getByText("OCI")).toBeInTheDocument();
      expect(screen.getByText("sha256:0123456789ab")).toBeInTheDocument();
      expect(within(row as HTMLElement).queryByText("main")).not.toBeInTheDocument();
    });

    it("renders an Update center marker for the reserved source and hides Edit and Delete", () => {
      mockUseCatalogSources.mockReturnValue({
        data: {
          items: [
            sourceFixture("varroa-update-center", {
              spec: { repoURL: undefined, revision: undefined },
            }),
          ],
        },
        isLoading: false,
        error: null,
      });
      renderPage();

      expect(screen.getByText("Update center")).toBeInTheDocument();
      expect(screen.queryByText("Edit")).not.toBeInTheDocument();
      expect(screen.getByText("Sync")).toBeInTheDocument();
      expect(screen.queryByText("Delete")).not.toBeInTheDocument();
    });

    it("edit of an OCI source opens on the OCI kind and switching to git clears ociRef", async () => {
      mockUpdateCatalogSource.mockResolvedValueOnce({});
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({
        data: {
          items: [
            sourceFixture("team-data-catalog", {
              spec: { repoURL: undefined, revision: undefined, ociRef: "ghcr.io/example/catalog:v1" },
            }),
          ],
        },
        isLoading: false,
        error: null,
      });
      renderPage();

      await user.click(screen.getByText("Edit"));
      expect(screen.getByLabelText("Source type")).toHaveValue("oci");
      expect(screen.getByDisplayValue("ghcr.io/example/catalog:v1")).toBeInTheDocument();

      await user.selectOptions(screen.getByLabelText("Source type"), "git");
      await user.type(
        screen.getByPlaceholderText("https://github.com/org/repo"),
        "https://github.com/example/team-data-catalog",
      );
      await user.click(screen.getByRole("button", { name: "Save" }));

      await waitFor(() => {
        expect(mockUpdateCatalogSource).toHaveBeenCalledTimes(1);
      });
      const body = mockUpdateCatalogSource.mock.calls[0][3];
      expect(body.spec).toHaveProperty("repoURL", "https://github.com/example/team-data-catalog");
      expect(body.spec).not.toHaveProperty("ociRef");
    });
  });

  describe("Delete dialog", () => {
    it("opens the delete confirmation dialog", async () => {
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({
        data: { items: [sourceFixture("source-a")] },
        isLoading: false,
        error: null,
      });
      renderPage();

      await user.click(screen.getByText("Delete"));

      expect(screen.getByText("Delete catalog source")).toBeInTheDocument();
      expect(screen.getByText("source-a", { selector: "b" })).toBeInTheDocument();
    });

    it("deletes a source via API when confirmed", async () => {
      mockDeleteCatalogSource.mockResolvedValueOnce(undefined);
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({
        data: { items: [sourceFixture("source-a")] },
        isLoading: false,
        error: null,
      });
      renderPage();

      await user.click(screen.getByText("Delete"));
      await user.click(screen.getAllByRole("button", { name: "Delete" })[1]);

      await waitFor(() => {
        expect(mockDeleteCatalogSource).toHaveBeenCalledWith(
          "core", "default", "source-a",
        );
      });
    });
  });

  it("a delete answered 404 closes the dialog and says the catalog source does not exist", async () => {
    mockDeleteCatalogSource.mockRejectedValueOnce(new ApiError(404, "This page does not exist.", { error: "catalogsource not found" }));
    const user = userEvent.setup();
    mockUseCatalogSources.mockReturnValue({
      data: { items: [sourceFixture("source-a")] },
      isLoading: false,
      error: null,
    });
    renderPage();

    await user.click(screen.getByText("Delete"));
    await user.click(screen.getAllByRole("button", { name: "Delete" })[1]);

    await waitFor(() => {
      expect(mockToast).toHaveBeenCalledWith('Catalog source "source-a" does not exist. Another user or process deleted it.');
      expect(screen.queryByText("Delete catalog source")).not.toBeInTheDocument();
    });
  });

  describe("Sync action", () => {
    it("triggers sync when Sync button is clicked", async () => {
      mockSyncCatalogSource.mockResolvedValueOnce(undefined);
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({
        data: { items: [sourceFixture("source-a")] },
        isLoading: false,
        error: null,
      });
      renderPage();

      await user.click(screen.getByText("Sync"));

      await waitFor(() => {
        expect(mockSyncCatalogSource).toHaveBeenCalledWith("core", "default", "source-a");
      });
    });
  });

  describe("Namespace-scoped permissions", () => {
    function sourceInNamespace(name: string, namespace: string) {
      const src = sourceFixture(name);
      return { ...src, metadata: { ...src.metadata, namespace } };
    }

    it("scoped perms shape renders a <select> constrained to the scoped namespace", async () => {
      mockUsePermissions.mockReturnValue({
        data: {
          global: {},
          scopes: [
            { capabilities: { catalogsources: { create: true } }, namespaces: ["team-a"], hasControllerSelector: false },
          ],
        },
      });
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({ data: { items: [] }, isLoading: false, error: null });
      renderPage();

      await user.click(screen.getByText("+ New source"));

      const select = screen.getByDisplayValue("team-a");
      expect(select.tagName).toBe("SELECT");
    });

    it("global perms shape renders a free-text input defaulting to varroa-system", async () => {
      mockUsePermissions.mockReturnValue({
        data: { global: { catalogsources: { create: true } }, scopes: [] },
      });
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({ data: { items: [] }, isLoading: false, error: null });
      renderPage();

      await user.click(screen.getByText("+ New source"));

      const input = screen.getByPlaceholderText("varroa-system") as HTMLInputElement;
      expect(input.tagName).toBe("INPUT");
      expect(input.value).toBe("varroa-system");
    });

    it('hides "+ New source" when the caller has neither a global nor scoped create grant', () => {
      mockUsePermissions.mockReturnValue({ data: { global: {}, scopes: [] } });
      mockUseCatalogSources.mockReturnValue({ data: { items: [] }, isLoading: false, error: null });
      renderPage();

      expect(screen.queryByText("+ New source")).not.toBeInTheDocument();
    });

    it("scoped user sees row actions only for sources in their own namespace", () => {
      mockUsePermissions.mockReturnValue({
        data: {
          global: {},
          scopes: [
            {
              capabilities: { catalogsources: { update: true, delete: true } },
              namespaces: ["team-a"],
              hasControllerSelector: false,
            },
          ],
        },
      });
      mockUseCatalogSources.mockReturnValue({
        data: { items: [sourceInNamespace("source-a", "team-a"), sourceInNamespace("source-b", "team-b")] },
        isLoading: false,
        error: null,
      });
      renderPage();

      // One Edit/Delete/Sync per allowed row (team-a), none for team-b.
      expect(screen.getAllByText("Edit")).toHaveLength(1);
      expect(screen.getAllByText("Delete")).toHaveLength(1);
      expect(screen.getAllByText("Sync")).toHaveLength(1);
    });

    it("a controller-selector-scoped grant must not make any namespace appear writable", () => {
      // Regression test: canDoInNamespace treats hasControllerSelector scopes as
      // permissive for any namespace, but the backend authorizer always denies
      // them for CatalogSource (controllerName is always ""). The page must not
      // leak this into "+ New source" or any row action.
      mockUsePermissions.mockReturnValue({
        data: {
          global: {},
          scopes: [
            {
              capabilities: { catalogsources: { create: true, update: true, delete: true } },
              namespaces: [],
              hasControllerSelector: true,
            },
          ],
        },
      });
      mockUseCatalogSources.mockReturnValue({
        data: { items: [sourceInNamespace("source-a", "team-a")] },
        isLoading: false,
        error: null,
      });
      renderPage();

      expect(screen.queryByText("+ New source")).not.toBeInTheDocument();
      expect(screen.queryByText("Edit")).not.toBeInTheDocument();
      expect(screen.queryByText("Delete")).not.toBeInTheDocument();
      expect(screen.queryByText("Sync")).not.toBeInTheDocument();
    });
  });

  describe("Webhook", () => {
    const hookOn = { spec: { webhook: { enabled: true } } };

    it("the checkbox sends webhook enabled in the create call", async () => {
      mockCreateCatalogSource.mockResolvedValueOnce({});
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({ data: { items: [] }, isLoading: false, error: null });
      renderPage();

      await user.click(screen.getByText("+ New source"));
      await user.type(screen.getByPlaceholderText("my-catalog"), "my-repo");
      await user.type(screen.getByPlaceholderText("https://github.com/org/repo"), "https://github.com/my-org/my-repo");
      await user.click(screen.getByRole("checkbox", { name: "Webhook" }));
      await user.click(screen.getByRole("button", { name: "Save" }));

      await waitFor(() => expect(mockCreateCatalogSource).toHaveBeenCalled());
      expect(mockCreateCatalogSource.mock.calls[0][2].spec.webhook).toEqual({ enabled: true });
    });

    it("a switch to OCI sends no webhook key", async () => {
      mockCreateCatalogSource.mockResolvedValueOnce({});
      const user = userEvent.setup();
      mockUseCatalogSources.mockReturnValue({ data: { items: [] }, isLoading: false, error: null });
      renderPage();

      await user.click(screen.getByText("+ New source"));
      await user.type(screen.getByPlaceholderText("my-catalog"), "my-catalog");
      await user.click(screen.getByRole("checkbox", { name: "Webhook" }));
      await user.selectOptions(screen.getByLabelText("Source type"), "oci");
      await user.type(screen.getByPlaceholderText("ghcr.io/org/catalog:v1"), "ghcr.io/org/catalog:v1");
      await user.click(screen.getByRole("button", { name: "Save" }));

      await waitFor(() => expect(mockCreateCatalogSource).toHaveBeenCalled());
      expect(mockCreateCatalogSource.mock.calls[0][2].spec).not.toHaveProperty("webhook");
    });

    it("a row with the webhook on shows the action and opens the dialog", async () => {
      mockGetCatalogSourceWebhook.mockResolvedValue({
        enabled: true,
        ready: false,
        secretName: "source-a-catalog-webhook",
        secretKey: "secret",
      });
      mockUseCatalogSources.mockReturnValue({
        data: { items: [sourceFixture("source-a", hookOn)] },
        isLoading: false,
        error: null,
      });
      const user = userEvent.setup();
      renderPage();

      await user.click(screen.getByRole("button", { name: "Webhook" }));

      expect(await screen.findByRole("dialog", { name: "Webhook of source-a" })).toBeInTheDocument();
      expect(mockGetCatalogSourceWebhook).toHaveBeenCalledWith("core", "default", "source-a");
    });

    it("a reader with only get and list has no Webhook action", () => {
      mockUsePermissions.mockReturnValue({
        data: { global: { catalogsources: { get: true, list: true } }, scopes: [] },
      });
      mockUseCatalogSources.mockReturnValue({
        data: { items: [sourceFixture("source-a", hookOn)] },
        isLoading: false,
        error: null,
      });
      renderPage();

      expect(screen.queryByRole("button", { name: "Webhook" })).not.toBeInTheDocument();
    });

    it("a row with the webhook off has no Webhook action", () => {
      mockUseCatalogSources.mockReturnValue({
        data: { items: [sourceFixture("source-a")] },
        isLoading: false,
        error: null,
      });
      renderPage();

      expect(screen.queryByRole("button", { name: "Webhook" })).not.toBeInTheDocument();
    });
  });
});
