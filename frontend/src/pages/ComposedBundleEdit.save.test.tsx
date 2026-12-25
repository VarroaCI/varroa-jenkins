import { describe, it, expect, vi, beforeEach } from "vitest";
import { screen, waitFor, fireEvent, render, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { ApiError } from "../hooks/useApi";
import type { ComposedInput } from "../types";
import ComposedBundleEdit from "./ComposedBundleEdit";

vi.mock("react-router-dom", async (importOriginal) => ({
  ...(await importOriginal<typeof import("react-router-dom")>()),
  useParams: () => ({ namespace: "default", name: "test-bundle" }),
  useNavigate: () => vi.fn(),
}));

vi.mock("../hooks/useConfigurationCluster", () => ({
  useConfigurationCluster: () => ({ cluster: "core", entry: null, ready: true }),
}));

const mockGet = vi.fn();
const mockUpdate = vi.fn();
const mockCreate = vi.fn();
vi.mock("../api/client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../api/client")>()),
  getComposedBundle: (...a: unknown[]) => mockGet(...a),
  updateComposedBundle: (...a: unknown[]) => mockUpdate(...a),
  createComposedBundle: (...a: unknown[]) => mockCreate(...a),
}));

vi.mock("../hooks/useControllers", () => ({
  useControllers: () => ({ data: [], isLoading: false, error: null }),
}));

vi.mock("../hooks/usePermissions", () => ({
  usePermissions: () => ({ data: { global: {}, scopes: [] } }),
  canDoAnywhere: () => true,
}));

vi.mock("../components/Toast", () => ({
  useToast: () => ({ toast: vi.fn() }),
}));

vi.mock("../hooks/useCatalog", () => ({
  useCatalogItems: () => ({
    data: {
      items: [{ name: "item-new", namespace: "default", type: "jcasc", displayName: "New", sourceRef: "src", valid: true }],
    },
    isLoading: false,
    error: null,
  }),
  useCatalogSources: () => ({ data: { items: [] }, isLoading: false, error: null }),
}));

// Each input sets every field that its kind has.
const itemA: ComposedInput = {
  itemRef: { name: "item-a", namespace: "platform", pinnedContentHash: "abc123", variables: { color: "red" } },
};
const itemB: ComposedInput = { itemRef: { name: "item-b" } };
const itemNew: ComposedInput = { itemRef: { name: "item-new", namespace: "default", variables: {} } };
const git: ComposedInput = {
  gitSource: { repoURL: "https://github.com/example/repo.git", path: "bundles/a", revision: "main", secretRef: "git-creds" },
};
const oci: ComposedInput = {
  ociSource: { ref: "registry.example.com/bundles:v1", secretRef: "pull-creds", path: "sub" },
};

const metadata = {
  name: "test-bundle",
  namespace: "default",
  resourceVersion: "12345",
  labels: { owner: "platform" },
  annotations: { "varroa.dev/rollout-paused": "true" },
};

function bundle(inputs: ComposedInput[]) {
  return {
    apiVersion: "varroa.dev/v1alpha1",
    kind: "ComposedBundle",
    metadata,
    spec: {
      displayName: "Test Bundle",
      description: "A bundle for testing",
      inputs,
      variables: { timezone: "UTC" },
      jcascMergeStrategy: "override",
    },
  };
}

async function openEditor(inputs: ComposedInput[]) {
  mockGet.mockImplementation((_cluster: string, _namespace: string, name: string) =>
    name === "test-bundle"
      ? Promise.resolve(bundle(inputs))
      : Promise.reject(new ApiError(404, "Not found")),
  );
  render(
    <MemoryRouter>
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <ComposedBundleEdit />
      </QueryClientProvider>
    </MemoryRouter>,
  );
  const count = inputs.filter((i) => i.itemRef).length;
  await screen.findByText(`Items (${count})`);
}

async function save() {
  fireEvent.click(screen.getByText("Save changes"));
  await waitFor(() => expect(mockUpdate).toHaveBeenCalled());
  return mockUpdate.mock.calls[0][3];
}

function removeItem(name: string) {
  const row = screen.getByText(name).parentElement!.parentElement!;
  fireEvent.click(within(row).getByTitle("Remove"));
}

describe("ComposedBundleEdit save", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    localStorage.clear();
    mockUpdate.mockResolvedValue({});
    mockCreate.mockResolvedValue({});
  });

  it("sends each field of the loaded bundle back when nothing changed", async () => {
    const inputs = [git, itemA, oci, itemB];
    await openEditor(inputs);

    const body = await save();
    expect(body.metadata).toEqual(metadata);
    expect(body.spec).toEqual(bundle(inputs).spec);
  });

  it("keeps the OCI input and the Git input on Save as new", async () => {
    const inputs = [oci, itemA, git, itemB];
    await openEditor(inputs);

    fireEvent.change(screen.getByPlaceholderText("My composed bundle"), { target: { value: "Copy" } });
    fireEvent.click(screen.getByText("Save as new"));

    await waitFor(() => expect(mockCreate).toHaveBeenCalled());
    expect(mockCreate.mock.calls[0][2].metadata).toEqual({ name: "copy" });
    expect(mockCreate.mock.calls[0][2].spec).toEqual({ ...bundle(inputs).spec, displayName: "Copy" });
  });

  it("puts a new item before the inputs that follow the last item", async () => {
    await openEditor([itemA, git, oci]);

    fireEvent.click(screen.getByText("+ Add to bundle"));
    await screen.findByText("Items (2)");

    expect((await save()).spec.inputs).toEqual([itemA, itemNew, git, oci]);
  });

  it("saves a bundle whose only input is an OCI input", async () => {
    await openEditor([oci]);

    expect(screen.getByText("Save changes")).not.toBeDisabled();
    expect((await save()).spec.inputs).toEqual([oci]);
  });

  it("keeps the order of the other inputs when an item is removed", async () => {
    await openEditor([itemA, oci, itemB]);

    removeItem("item-a");
    await screen.findByText("Items (1)");

    expect((await save()).spec.inputs).toEqual([oci, itemB]);
  });

  it("keeps the variables of the bundle after Clear", async () => {
    await openEditor([itemA, git]);

    fireEvent.click(screen.getByText("Clear"));
    await screen.findByText("Items (0)");

    const { spec } = await save();
    expect(spec.inputs).toEqual([git]);
    expect(spec.variables).toEqual({ timezone: "UTC" });
  });
});
