import { describe, it, expect, vi, beforeEach } from "vitest";
import { ApiError } from "../hooks/useApi";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import TenantForm from "./TenantForm";

const mockNavigate = vi.fn();
let mockParams: { name?: string } = {};
vi.mock("react-router-dom", async () => {
  const actual = await vi.importActual("react-router-dom");
  return {
    ...actual,
    useNavigate: () => mockNavigate,
    useParams: () => mockParams,
  };
});

const mockGetTenant = vi.fn();
const mockCreateTenant = vi.fn();
const mockUpdateTenant = vi.fn();
const mockListRoles = vi.fn();
const mockListComposedBundles = vi.fn();
vi.mock("../api/client", () => ({
  getTenant: (...args: unknown[]) => mockGetTenant(...args),
  createTenant: (...args: unknown[]) => mockCreateTenant(...args),
  updateTenant: (...args: unknown[]) => mockUpdateTenant(...args),
  listRoles: (...args: unknown[]) => mockListRoles(...args),
  listComposedBundles: (...args: unknown[]) => mockListComposedBundles(...args),
}));

const mockUseClustersData = {
  data: [{ name: "core", core: true }],
};
vi.mock("../hooks/useClusters", () => ({
  useClusters: () => mockUseClustersData,
}));

const mockFeatures = vi.fn();
vi.mock("../context/FeaturesContext", () => ({ useFeatures: () => mockFeatures() }));

const bundleList = {
  items: [
    {
      apiVersion: "varroa.dev/v1alpha1",
      kind: "ComposedBundle",
      metadata: { name: "starter", namespace: "team-alpha" },
      spec: { inputs: [] },
    },
  ],
};

describe("TenantForm", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockParams = {};
    mockFeatures.mockReturnValue({ agentTasks: false, secretsEngine: false });
    mockListRoles.mockResolvedValue({ items: [{ metadata: { name: "developer" } }] });
    mockListComposedBundles.mockResolvedValue(bundleList);
    mockCreateTenant.mockResolvedValue({ name: "alpha-team" });
    mockUpdateTenant.mockResolvedValue({ name: "alpha-team" });
  });

  it("shows the conflict message on a create over an existing name", async () => {
    mockCreateTenant.mockRejectedValueOnce(new ApiError(409, "x", { error: "already exists" }));
    const user = userEvent.setup();
    render(<TenantForm />);

    const nameInput = screen.getByText("Name").nextElementSibling as HTMLInputElement;
    await user.type(nameInput, "alpha-team");
    await user.type(screen.getAllByPlaceholderText("Username")[0], "alice");
    await user.type(screen.getAllByPlaceholderText("Namespace")[0], "team-alpha");
    await user.click(screen.getByText("Create"));

    expect(await screen.findByText("A tenant with this name already exists.")).toBeInTheDocument();
  });

  it("sends the resourceVersion of the read on an update", async () => {
    const user = userEvent.setup();
    mockParams = { name: "payments" };
    mockGetTenant.mockResolvedValue({
      name: "payments",
      metadata: { resourceVersion: "7" },
      members: ["alice"],
      namespaces: ["ns1"],
      roleRef: "developer",
    });

    render(<TenantForm />);

    await waitFor(() => {
      expect(screen.getByText("Update")).toBeInTheDocument();
    });
    await user.click(screen.getByText("Update"));

    await waitFor(() => {
      expect(mockUpdateTenant).toHaveBeenCalled();
    });
    const body = mockUpdateTenant.mock.calls[0][1];
    expect(body.metadata).toEqual({ resourceVersion: "7" });
  });

  it("saves a tenant that has no member and no subject", async () => {
    const user = userEvent.setup();
    mockParams = { name: "payments" };
    mockGetTenant.mockResolvedValue({
      name: "payments",
      metadata: { resourceVersion: "7" },
      namespaces: ["ns1"],
    });

    render(<TenantForm />);

    await user.click(await screen.findByText("Update"));

    await waitFor(() => {
      expect(mockUpdateTenant).toHaveBeenCalled();
    });
    const body = mockUpdateTenant.mock.calls[0][1];
    expect(body.members).toEqual([]);
    expect(body.subjects).toEqual([]);
  });

  it("creates a tenant with no member and no subject", async () => {
    const user = userEvent.setup();
    render(<TenantForm />);

    await user.type(screen.getByText("Name").nextElementSibling as HTMLInputElement, "payments");
    await user.type(screen.getAllByPlaceholderText("Namespace")[0], "ns1");
    await user.click(screen.getByText("Create"));

    await waitFor(() => {
      expect(mockCreateTenant).toHaveBeenCalled();
    });
    expect(mockCreateTenant.mock.calls[0][0]).toMatchObject({ members: [], subjects: [] });
  });

  it("shows the conflict note when another writer changed the tenant", async () => {
    const user = userEvent.setup();
    mockParams = { name: "payments" };
    mockGetTenant.mockResolvedValue({
      name: "payments",
      metadata: { resourceVersion: "7" },
      members: ["alice"],
      namespaces: ["ns1"],
      roleRef: "developer",
    });
    mockUpdateTenant.mockRejectedValueOnce(new ApiError(409, "x", { error: "changed" }));

    render(<TenantForm />);

    await waitFor(() => {
      expect(screen.getByText("Update")).toBeInTheDocument();
    });
    await user.click(screen.getByText("Update"));

    expect(await screen.findByText(/Another user or tool changed this tenant/)).toBeInTheDocument();
    expect(mockNavigate).not.toHaveBeenCalled();
  });

  it("keeps the bundles of the selected cluster when the read of the previous cluster ends later", async () => {
    const user = userEvent.setup();
    mockUseClustersData.data = [
      { name: "core", core: true },
      { name: "member-b", core: false },
    ];
    try {
      let resolveCore!: (value: unknown) => void;
      mockListComposedBundles.mockImplementation((cluster: string) =>
        cluster === "core"
          ? new Promise((resolve) => {
              resolveCore = resolve;
            })
          : Promise.resolve({
              items: [
                {
                  apiVersion: "varroa.dev/v1alpha1",
                  kind: "ComposedBundle",
                  metadata: { name: "edge", namespace: "beta-ns" },
                  spec: { inputs: [] },
                },
              ],
            }),
      );
      render(<TenantForm />);

      await user.click(screen.getByLabelText(/Pipelines tenant/));
      const sel = screen.getByText("Select a cluster").closest("select")!;
      await user.selectOptions(sel, "core");
      await user.selectOptions(sel, "member-b");
      expect(await screen.findByText("beta-ns/edge")).toBeInTheDocument();

      await act(async () => {
        resolveCore(bundleList);
        await new Promise((r) => setTimeout(r, 0));
      });

      expect(screen.getByText("beta-ns/edge")).toBeInTheDocument();
      expect(screen.queryByText("team-alpha/starter")).not.toBeInTheDocument();
    } finally {
      mockUseClustersData.data = [{ name: "core", core: true }];
    }
  });

  it("emits pipelines with the selected bundle's namespace explicitly", async () => {
    const user = userEvent.setup();
    render(<TenantForm />);

    const nameInput = screen.getByText("Name").nextElementSibling as HTMLInputElement;
    await user.type(nameInput, "alpha-team");
    await user.type(screen.getAllByPlaceholderText("Username")[0], "alice");
    await user.type(screen.getAllByPlaceholderText("Namespace")[0], "team-alpha");

    await user.click(screen.getByLabelText(/Pipelines tenant/));
    await user.type(screen.getByPlaceholderText("JenkinsVersionProfile name"), "lts-2.479");
    await user.type(screen.getByPlaceholderText("CellPool name (optional)"), "solo");

    await user.selectOptions(screen.getByText("Select a namespace").closest("select")!, "team-alpha");
    await user.selectOptions(screen.getByText("Select a cluster").closest("select")!, "core");

    await waitFor(() => {
      expect(mockListComposedBundles).toHaveBeenCalledWith("core");
    });

    const bundleSelect = screen.getByText("No bundle").closest("select")!;
    await waitFor(() => {
      expect(screen.getByText("team-alpha/starter")).toBeInTheDocument();
    });
    await user.selectOptions(bundleSelect, "team-alpha::starter");

    await user.click(screen.getByText("Create"));

    await waitFor(() => {
      expect(mockCreateTenant).toHaveBeenCalled();
    });
    const body = mockCreateTenant.mock.calls[0][0];
    expect(body.metadata).toBeUndefined();
    expect(body.pipelines).toEqual({
      profile: "lts-2.479",
      cellPool: "solo",
      agentNamespace: "team-alpha",
      composedBundleRef: { name: "starter", namespace: "team-alpha" },
      interruptedRetry: "manual",
      concurrency: "allow",
      cronBackstop: true,
      cronCatchUp: "one",
      badge: { enabled: false },
    });
  });

  describe("a tenant with a stored bundle", () => {
    const tenant = {
      name: "alpha",
      metadata: { resourceVersion: "7" },
      namespaces: ["alpha-ns"],
      pipelines: {
        profile: "lts",
        agentNamespace: "alpha-ns",
        composedBundleRef: { name: "pipelines", namespace: "alpha-ns" },
      },
    };
    const clusterSelect = () => screen.getByText("Select a cluster").closest("select")!;
    const bundleSelect = () => screen.getByText("No bundle").closest("select")!;
    const shownBundle = () => bundleSelect().selectedOptions[0].textContent;
    const savedPipelines = async (user: ReturnType<typeof userEvent.setup>) => {
      await user.click(screen.getByText("Update"));
      await waitFor(() => expect(mockUpdateTenant).toHaveBeenCalled());
      return mockUpdateTenant.mock.calls[0][1].pipelines;
    };

    beforeEach(() => {
      mockParams = { name: "alpha" };
      mockGetTenant.mockResolvedValue(tenant);
    });

    it("shows the stored bundle with no cluster selected and keeps it on save", async () => {
      const user = userEvent.setup();
      render(<TenantForm />);
      await screen.findByText("Update");

      expect(clusterSelect()).toHaveValue("");
      expect(shownBundle()).toBe("alpha-ns/pipelines");
      expect(mockListComposedBundles).not.toHaveBeenCalled();
      expect((await savedPipelines(user)).composedBundleRef).toEqual({ name: "pipelines", namespace: "alpha-ns" });
    });

    it("removes the bundle with no cluster selected", async () => {
      const user = userEvent.setup();
      render(<TenantForm />);
      await screen.findByText("Update");

      await user.selectOptions(bundleSelect(), "No bundle");
      expect(shownBundle()).toBe("No bundle");
      expect(screen.getByText("alpha-ns/pipelines")).toBeInTheDocument();
      expect((await savedPipelines(user)).composedBundleRef).toBeUndefined();
    });

    it("keeps the stored bundle shown when the list of the cluster does not hold it", async () => {
      const user = userEvent.setup();
      render(<TenantForm />);
      await screen.findByText("Update");

      await user.selectOptions(clusterSelect(), "core");
      await screen.findByText("team-alpha/starter");
      expect(shownBundle()).toBe("alpha-ns/pipelines");

      await user.selectOptions(bundleSelect(), "team-alpha/starter");
      expect((await savedPipelines(user)).composedBundleRef).toEqual({ name: "starter", namespace: "team-alpha" });
    });

    it("offers no bundle of the earlier cluster while the list of the next cluster loads", async () => {
      mockUseClustersData.data = [
        { name: "core", core: true },
        { name: "member-b", core: false },
      ];
      try {
        const other = { ...bundleList.items[0], metadata: { name: "other", namespace: "alpha-ns" } };
        mockListComposedBundles.mockImplementation((cluster: string) =>
          cluster === "core" ? Promise.resolve({ items: [...bundleList.items, other] }) : new Promise(() => {}),
        );
        const user = userEvent.setup();
        render(<TenantForm />);
        await screen.findByText("Update");

        await user.selectOptions(clusterSelect(), "core");
        await screen.findByText("team-alpha/starter");
        await user.selectOptions(bundleSelect(), "alpha-ns/other");
        await user.selectOptions(clusterSelect(), "member-b");

        expect(mockListComposedBundles).toHaveBeenLastCalledWith("member-b");
        expect([...bundleSelect().options].map((o) => o.textContent)).toEqual([
          "No bundle",
          "alpha-ns/pipelines",
          "alpha-ns/other",
        ]);
        expect(shownBundle()).toBe("alpha-ns/other");
      } finally {
        mockUseClustersData.data = [{ name: "core", core: true }];
      }
    });

    it("shows the bare name of a stored bundle with no namespace", async () => {
      mockGetTenant.mockResolvedValue({
        ...tenant,
        pipelines: { ...tenant.pipelines, composedBundleRef: { name: "pipelines" } },
      });
      render(<TenantForm />);
      await screen.findByText("Update");

      expect(shownBundle()).toBe("pipelines");
    });

    it("shows the stored bundle once when the list of the cluster holds it", async () => {
      mockListComposedBundles.mockResolvedValue({
        items: [...bundleList.items, { ...bundleList.items[0], metadata: { name: "pipelines", namespace: "alpha-ns" } }],
      });
      const user = userEvent.setup();
      render(<TenantForm />);
      await screen.findByText("Update");

      await user.selectOptions(clusterSelect(), "core");
      await screen.findByText("team-alpha/starter");
      expect(screen.getAllByText("alpha-ns/pipelines")).toHaveLength(1);
      expect(shownBundle()).toBe("alpha-ns/pipelines");
    });
  });

  it("keeps a new bundle shown after a change of the cluster", async () => {
    const user = userEvent.setup();
    render(<TenantForm />);
    await user.click(screen.getByLabelText(/Pipelines tenant/));
    const clusterSelect = screen.getByText("Select a cluster").closest("select")!;
    const bundleSelect = screen.getByText("No bundle").closest("select")!;
    expect(bundleSelect).toBeDisabled();

    await user.selectOptions(clusterSelect, "core");
    await screen.findByText("team-alpha/starter");
    await user.selectOptions(bundleSelect, "team-alpha/starter");
    await user.selectOptions(clusterSelect, "");

    expect(bundleSelect.selectedOptions[0].textContent).toBe("team-alpha/starter");
  });

  it("sends no roleRef for a tenant that has none", async () => {
    const user = userEvent.setup();
    mockParams = { name: "payments" };
    mockGetTenant.mockResolvedValue({ name: "payments", metadata: { resourceVersion: "7" }, namespaces: ["ns1"] });
    render(<TenantForm />);

    await user.click(await screen.findByText("Update"));
    await waitFor(() => expect(mockUpdateTenant).toHaveBeenCalled());
    expect(mockUpdateTenant.mock.calls[0][1].roleRef).toBeUndefined();
  });

  it("sends the role that the person selects for a tenant that has none", async () => {
    const user = userEvent.setup();
    mockListRoles.mockResolvedValue({ items: [{ metadata: { name: "developer" } }, { metadata: { name: "viewer" } }] });
    mockParams = { name: "payments" };
    mockGetTenant.mockResolvedValue({ name: "payments", metadata: { resourceVersion: "7" }, namespaces: ["ns1"] });
    render(<TenantForm />);

    await screen.findByText("Update");
    await user.selectOptions((await screen.findByText("viewer")).closest("select")!, "viewer");
    await user.click(screen.getByText("Update"));
    await waitFor(() => expect(mockUpdateTenant).toHaveBeenCalled());
    expect(mockUpdateTenant.mock.calls[0][1].roleRef).toBe("viewer");
  });

  it("keeps a stored developer role on save", async () => {
    const user = userEvent.setup();
    mockParams = { name: "payments" };
    mockGetTenant.mockResolvedValue({
      name: "payments",
      metadata: { resourceVersion: "7" },
      namespaces: ["ns1"],
      roleRef: "developer",
    });
    render(<TenantForm />);

    await user.click(await screen.findByText("Update"));
    await waitFor(() => expect(mockUpdateTenant).toHaveBeenCalled());
    expect(mockUpdateTenant.mock.calls[0][1].roleRef).toBe("developer");
  });

  it("emits the seven pipelines ledger and rehydration settings when changed", async () => {
    const user = userEvent.setup();
    render(<TenantForm />);

    const nameInput = screen.getByText("Name").nextElementSibling as HTMLInputElement;
    await user.type(nameInput, "gamma-tenant");
    await user.type(screen.getAllByPlaceholderText("Username")[0], "carol");
    await user.type(screen.getAllByPlaceholderText("Namespace")[0], "tenant-gamma");

    await user.click(screen.getByLabelText(/Pipelines tenant/));
    await user.type(screen.getByPlaceholderText("JenkinsVersionProfile name"), "lts");
    await user.selectOptions(screen.getByText("Select a namespace").closest("select")!, "tenant-gamma");

    await user.type(screen.getByPlaceholderText("10"), "5");
    await user.type(screen.getByPlaceholderText("30m"), "45m");
    await user.selectOptions(screen.getByText("Manual").closest("select")!, "automatic");
    await user.selectOptions(screen.getByText("Allow (run side by side)").closest("select")!, "cancelInProgress");
    await user.click(screen.getByLabelText(/Backstop cron scheduler/));
    await user.click(screen.getByLabelText(/Anonymous build badges/));
    await user.selectOptions(screen.getByText("Fire newest missed occurrence").closest("select")!, "none");
    await user.type(screen.getByPlaceholderText("5m"), "10m");

    await user.click(screen.getByText("Create"));

    await waitFor(() => {
      expect(mockCreateTenant).toHaveBeenCalled();
    });
    const body = mockCreateTenant.mock.calls[0][0];
    expect(body.pipelines).toMatchObject({
      rehydrateBuilds: 5,
      rehydrateDeadline: "45m",
      interruptedRetry: "automatic",
      concurrency: "cancelInProgress",
      badge: { enabled: true },
      cronBackstop: false,
      cronCatchUp: "none",
      cronGrace: "10m",
    });
  });

  it("shows the placement on the edit view", async () => {
    mockParams = { name: "alpha-team" };
    mockGetTenant.mockResolvedValue({
      name: "alpha-team",
      members: ["alice"],
      namespaces: ["team-alpha"],
      roleRef: "developer",
      pipelines: { profile: "lts-2.479", agentNamespace: "team-alpha" },
      placement: { cluster: "core", cell: "cell-lts-0", cellNamespace: "varroa-cells", generation: 2 },
      conditions: [{ type: "Placed", status: "True", reason: "TenantPlaced" }],
    });

    render(<TenantForm />);

    await waitFor(() => {
      expect(screen.getByText(/core\/varroa-cells\/cell-lts-0/)).toBeInTheDocument();
    });
    expect(screen.getByText("Placed")).toBeInTheDocument();
  });

  it("shows the rehydration status on the edit view", async () => {
    mockParams = { name: "alpha-team" };
    mockGetTenant.mockResolvedValue({
      name: "alpha-team",
      members: ["alice"],
      namespaces: ["team-alpha"],
      roleRef: "developer",
      pipelines: { profile: "lts-2.479", agentNamespace: "team-alpha" },
      placement: { cluster: "core", cell: "cell-lts-0", cellNamespace: "varroa-cells", generation: 2 },
      conditions: [
        { type: "Placed", status: "True", reason: "TenantPlaced" },
        { type: "Rehydrated", status: "False", reason: "RehydrationPending" },
      ],
      rehydration: { records: 8, truncated: false, unseededJobs: 1 },
    });

    render(<TenantForm />);

    await waitFor(() => {
      expect(screen.getByText("RehydrationPending")).toBeInTheDocument();
    });
    expect(screen.getByText(/8 record\(s\).*1 job\(s\) unseeded/)).toBeInTheDocument();
  });

  it("lists tenant warnings on the edit view", async () => {
    mockParams = { name: "alpha-team" };
    mockGetTenant.mockResolvedValue({
      name: "alpha-team",
      members: ["alice"],
      namespaces: ["team-alpha"],
      roleRef: "developer",
      pipelines: { profile: "lts-2.479", agentNamespace: "team-alpha" },
      placement: { cluster: "core", cell: "cell-lts-0", cellNamespace: "varroa-cells", generation: 1 },
      conditions: [
        { type: "Placed", status: "True", reason: "TenantPlaced" },
        {
          type: "TenantWarnings",
          status: "True",
          reason: "BundleKeysIgnored",
          message: "alpha-team: BundleKeysIgnored: jenkins.yaml keys were dropped",
        },
      ],
    });

    render(<TenantForm />);

    await waitFor(() => {
      expect(screen.getByText("BundleKeysIgnored")).toBeInTheDocument();
    });
    expect(
      screen.getByText("alpha-team: BundleKeysIgnored: jenkins.yaml keys were dropped"),
    ).toBeInTheDocument();
  });

  it("emits a job export with its callers", async () => {
    const user = userEvent.setup();
    render(<TenantForm />);

    const nameInput = screen.getByText("Name").nextElementSibling as HTMLInputElement;
    await user.type(nameInput, "payments");
    await user.type(screen.getAllByPlaceholderText("Username")[0], "alice");
    await user.type(screen.getAllByPlaceholderText("Namespace")[0], "ns1");

    await user.click(screen.getByLabelText(/Pipelines tenant/));
    await user.type(screen.getByPlaceholderText("JenkinsVersionProfile name"), "lts");
    await user.selectOptions(screen.getByText("Select a namespace").closest("select")!, "ns1");
    await user.click(screen.getByText("+ Add export"));
    await user.type(screen.getByPlaceholderText("release/*"), "release/*");
    await user.type(screen.getByPlaceholderText("Tenant name"), "search");

    await user.click(screen.getByText("Create"));

    await waitFor(() => {
      expect(mockCreateTenant).toHaveBeenCalled();
    });
    const body = mockCreateTenant.mock.calls[0][0];
    expect(body.pipelines.exports).toEqual([{ job: "release/*", callers: ["search"] }]);
  });

  it("emits a locks export with its callers", async () => {
    const user = userEvent.setup();
    render(<TenantForm />);

    const nameInput = screen.getByText("Name").nextElementSibling as HTMLInputElement;
    await user.type(nameInput, "payments");
    await user.type(screen.getAllByPlaceholderText("Username")[0], "alice");
    await user.type(screen.getAllByPlaceholderText("Namespace")[0], "ns1");

    await user.click(screen.getByLabelText(/Pipelines tenant/));
    await user.type(screen.getByPlaceholderText("JenkinsVersionProfile name"), "lts");
    await user.selectOptions(screen.getByText("Select a namespace").closest("select")!, "ns1");
    await user.click(screen.getByText("+ Add export"));
    await user.selectOptions(screen.getByText("Job pattern").closest("select")!, "locks");
    await user.type(screen.getByPlaceholderText("deploy-prod"), "deploy-prod");
    await user.type(screen.getByPlaceholderText("Tenant name"), "alpha");

    await user.click(screen.getByText("Create"));

    await waitFor(() => {
      expect(mockCreateTenant).toHaveBeenCalled();
    });
    const body = mockCreateTenant.mock.calls[0][0];
    expect(body.pipelines.exports).toEqual([{ locks: ["deploy-prod"], callers: ["alpha"] }]);
  });

  it("refuses a pipelines tenant with no version profile or agent namespace", async () => {
    const user = userEvent.setup();
    render(<TenantForm />);

    const nameInput = screen.getByText("Name").nextElementSibling as HTMLInputElement;
    await user.type(nameInput, "payments");
    await user.type(screen.getAllByPlaceholderText("Username")[0], "alice");
    await user.type(screen.getAllByPlaceholderText("Namespace")[0], "ns1");

    await user.click(screen.getByLabelText(/Pipelines tenant/));
    await user.click(screen.getByText("Create"));

    expect(await screen.findByText("Version profile is required")).toBeInTheDocument();
    expect(screen.getByText("Agent namespace is required")).toBeInTheDocument();
    expect(mockCreateTenant).not.toHaveBeenCalled();
  });

  it("marks the version profile and agent namespace as required", async () => {
    const user = userEvent.setup();
    render(<TenantForm />);

    await user.click(screen.getByLabelText(/Pipelines tenant/));

    expect(screen.getByPlaceholderText("JenkinsVersionProfile name")).toHaveAttribute("aria-required", "true");
    expect(screen.getByText("Select a namespace").closest("select")).toHaveAttribute("aria-required", "true");
  });

  it("rejects a submitted export that names neither a job pattern nor a caller", async () => {
    const user = userEvent.setup();
    render(<TenantForm />);

    const nameInput = screen.getByText("Name").nextElementSibling as HTMLInputElement;
    await user.type(nameInput, "payments");
    await user.type(screen.getAllByPlaceholderText("Username")[0], "alice");
    await user.type(screen.getAllByPlaceholderText("Namespace")[0], "ns1");

    await user.click(screen.getByLabelText(/Pipelines tenant/));
    await user.click(screen.getByText("+ Add export"));

    await user.click(screen.getByText("Create"));

    expect(await screen.findByText("Export 1: a job pattern is required")).toBeInTheDocument();
    expect(screen.getByText("Export 1: at least one caller is required")).toBeInTheDocument();
    expect(mockCreateTenant).not.toHaveBeenCalled();
  });

  it("preserves pipelines.notifications on save", async () => {
    const user = userEvent.setup();
    mockParams = { name: "payments" };
    mockGetTenant.mockResolvedValue({
      name: "payments",
      members: ["alice"],
      namespaces: ["ns1"],
      roleRef: "developer",
      pipelines: {
        profile: "lts",
        agentNamespace: "ns1",
        notifications: {
          webhook: { url: "https://hooks.example.test/varroa", secretRef: { name: "hook", key: "signing" } },
        },
      },
    });

    render(<TenantForm />);

    await waitFor(() => {
      expect(screen.getByText("Update")).toBeInTheDocument();
    });
    await user.click(screen.getByText("Update"));

    await waitFor(() => {
      expect(mockUpdateTenant).toHaveBeenCalled();
    });
    const body = mockUpdateTenant.mock.calls[0][1];
    expect(body.pipelines.notifications).toEqual({
      webhook: { url: "https://hooks.example.test/varroa", secretRef: { name: "hook", key: "signing" } },
    });
  });

  it("keeps pipelines.triggers on save", async () => {
    const user = userEvent.setup();
    mockParams = { name: "payments" };
    mockGetTenant.mockResolvedValue({
      name: "payments",
      members: ["alice"],
      namespaces: ["ns1"],
      roleRef: "developer",
      pipelines: {
        profile: "lts",
        agentNamespace: "ns1",
        triggers: { commentPattern: "^/retest$", checksRerun: false },
      },
    });

    render(<TenantForm />);

    await waitFor(() => {
      expect(screen.getByText("Update")).toBeInTheDocument();
    });
    await user.click(screen.getByText("Update"));

    await waitFor(() => {
      expect(mockUpdateTenant).toHaveBeenCalled();
    });
    const body = mockUpdateTenant.mock.calls[0][1];
    expect(body.pipelines.triggers).toEqual({ commentPattern: "^/retest$", checksRerun: false });
  });

  it("keeps the secrets block on save", async () => {
    const user = userEvent.setup();
    const secrets = {
      credentials: [
        {
          id: "deploy-key",
          kind: "usernamePassword",
          use: "pipeline",
          username: "deploy-user",
          encoding: "text",
          from: { engine: "main", role: "app-main", path: "kv/app", fields: { password: "token" } },
          allowedHosts: ["git.example.org"],
        },
      ],
    };
    mockParams = { name: "payments" };
    mockGetTenant.mockResolvedValue({
      name: "payments",
      members: ["alice"],
      namespaces: ["ns1"],
      roleRef: "developer",
      pipelines: { profile: "lts", agentNamespace: "ns1", secrets },
    });

    render(<TenantForm />);
    const member = await screen.findByDisplayValue("alice");
    // The form shows nothing of a declaration.
    for (const text of ["deploy-key", "deploy-user", "app-main", "kv/app", "git.example.org"]) {
      expect(screen.queryByDisplayValue(text)).not.toBeInTheDocument();
      expect(screen.queryByText(text)).not.toBeInTheDocument();
    }
    await user.clear(member);
    await user.type(member, "bob");
    await user.click(screen.getByText("Update"));

    await waitFor(() => {
      expect(mockUpdateTenant).toHaveBeenCalled();
    });
    const body = mockUpdateTenant.mock.calls[0][1];
    expect(body.members).toEqual(["bob"]);
    expect(body.pipelines.secrets).toEqual(secrets);
  });

  it("loads existing exports of both kinds on the edit view", async () => {
    mockParams = { name: "payments" };
    mockGetTenant.mockResolvedValue({
      name: "payments",
      members: ["alice"],
      namespaces: ["ns1"],
      roleRef: "developer",
      pipelines: {
        profile: "lts",
        agentNamespace: "ns1",
        exports: [
          { job: "release/*", callers: ["payments", "search"] },
          { locks: ["deploy-prod"], callers: ["alpha"] },
        ],
      },
    });

    render(<TenantForm />);

    await waitFor(() => {
      expect(screen.getByDisplayValue("release/*")).toBeInTheDocument();
    });
    expect(screen.getByDisplayValue("deploy-prod")).toBeInTheDocument();
    expect(screen.getByDisplayValue("payments")).toBeInTheDocument();
    expect(screen.getByDisplayValue("alpha")).toBeInTheDocument();
  });

  const taskExportTenant = {
    name: "payments",
    metadata: { resourceVersion: "7" },
    namespaces: ["ns1"],
    pipelines: {
      profile: "lts",
      agentNamespace: "ns1",
      exports: [
        { job: "release/*", callers: ["search"] },
        { tasks: ["review", "fix"], callers: ["alpha"] },
      ],
    },
  };

  it("keeps a task export on save", async () => {
    const user = userEvent.setup();
    mockFeatures.mockReturnValue({ agentTasks: true, secretsEngine: false });
    mockParams = { name: "payments" };
    mockGetTenant.mockResolvedValue(taskExportTenant);
    render(<TenantForm />);

    expect(await screen.findByDisplayValue("review")).toBeInTheDocument();
    expect(screen.getAllByLabelText("Export kind")[1]).toHaveValue("tasks");
    await user.click(screen.getByText("Update"));
    await waitFor(() => expect(mockUpdateTenant).toHaveBeenCalled());
    expect(mockUpdateTenant.mock.calls[0][1].pipelines.exports).toEqual(taskExportTenant.pipelines.exports);
  });

  it("adds a task export with its names and its callers", async () => {
    const user = userEvent.setup();
    mockFeatures.mockReturnValue({ agentTasks: true, secretsEngine: false });
    mockParams = { name: "payments" };
    mockGetTenant.mockResolvedValue({ ...taskExportTenant, pipelines: { profile: "lts", agentNamespace: "ns1" } });
    render(<TenantForm />);

    await user.click(await screen.findByText("+ Add export"));
    await user.selectOptions(screen.getByLabelText("Export kind"), "tasks");
    await user.type(screen.getByPlaceholderText("Tenant name"), "alpha");
    await user.click(screen.getByText("Update"));
    expect(await screen.findByText("Export 1: at least one task name is required")).toBeInTheDocument();
    expect(mockUpdateTenant).not.toHaveBeenCalled();

    await user.type(screen.getByPlaceholderText(/^Task name/), "review");
    await user.click(screen.getByText("+ Add task"));
    await user.type(screen.getAllByPlaceholderText(/^Task name/)[1], "fix");
    await user.click(screen.getByText("Update"));
    await waitFor(() => expect(mockUpdateTenant).toHaveBeenCalled());
    expect(mockUpdateTenant.mock.calls[0][1].pipelines.exports).toEqual([{ tasks: ["review", "fix"], callers: ["alpha"] }]);
  });

  it("sends each stored export value as it is", async () => {
    const user = userEvent.setup();
    mockFeatures.mockReturnValue({ agentTasks: true, secretsEngine: false });
    mockParams = { name: "payments" };
    const exports = [
      { job: "release/* ", callers: [" search"] },
      { locks: [" deploy-*", "db"], callers: ["alpha "] },
      { tasks: ["review ", "fix"], callers: ["alpha", " beta"] },
    ];
    mockGetTenant.mockResolvedValue({ ...taskExportTenant, pipelines: { ...taskExportTenant.pipelines, exports } });
    render(<TenantForm />);

    // A change of one value leaves each other value as it is.
    const fix = await screen.findByDisplayValue("fix");
    await user.type(fix, "es");
    await user.click(screen.getByText("Update"));
    await waitFor(() => expect(mockUpdateTenant).toHaveBeenCalled());
    expect(mockUpdateTenant.mock.calls[0][1].pipelines.exports).toEqual([
      exports[0],
      exports[1],
      { tasks: ["review ", "fixes"], callers: ["alpha", " beta"] },
    ]);
  });

  it.each([
    ["a job", { job: "release/*", callers: ["search"] }, "release/*"],
    ["a lock", { locks: ["deploy-prod"], callers: ["search"] }, "deploy-prod"],
    ["a task", { tasks: ["review"], callers: ["search"] }, "review"],
    ["a caller", { tasks: ["review"], callers: ["search"] }, "search"],
  ])("refuses white space at the end of %s", async (_name, entry, value) => {
    const user = userEvent.setup();
    mockFeatures.mockReturnValue({ agentTasks: true, secretsEngine: false });
    mockParams = { name: "payments" };
    mockGetTenant.mockResolvedValue({ ...taskExportTenant, pipelines: { ...taskExportTenant.pipelines, exports: [entry] } });
    render(<TenantForm />);

    await user.type(await screen.findByDisplayValue(value), " ");
    await user.click(screen.getByText("Update"));
    expect(await screen.findByText(`Export 1: remove the white space at the start or the end of "${value} "`)).toBeInTheDocument();
    expect(mockUpdateTenant).not.toHaveBeenCalled();
  });

  it("refuses a white space value that only another field or row stores", async () => {
    const user = userEvent.setup();
    mockFeatures.mockReturnValue({ agentTasks: true, secretsEngine: false });
    mockParams = { name: "payments" };
    const exports = [{ tasks: [" review", "fix"], callers: ["alpha"] }];
    mockGetTenant.mockResolvedValue({ ...taskExportTenant, pipelines: { ...taskExportTenant.pipelines, exports } });
    render(<TenantForm />);
    const refused = 'Export 1: remove the white space at the start or the end of " review"';

    const caller = await screen.findByDisplayValue("alpha");
    await user.clear(caller);
    await user.type(caller, " review");
    await user.click(screen.getByText("Update"));
    expect(await screen.findAllByText(refused)).toHaveLength(1);

    await user.clear(caller);
    await user.type(caller, "alpha");
    const fix = screen.getByDisplayValue("fix");
    await user.clear(fix);
    await user.type(fix, " review");
    await user.click(screen.getByText("Update"));
    expect(await screen.findAllByText(refused)).toHaveLength(1);
    expect(mockUpdateTenant).not.toHaveBeenCalled();
  });

  it("keeps the stored value of a row after the removal of the row before it", async () => {
    const user = userEvent.setup();
    mockFeatures.mockReturnValue({ agentTasks: true, secretsEngine: false });
    mockParams = { name: "payments" };
    const exports = [{ tasks: ["fix", " review"], callers: ["alpha", " beta"] }];
    mockGetTenant.mockResolvedValue({ ...taskExportTenant, pipelines: { ...taskExportTenant.pipelines, exports } });
    render(<TenantForm />);

    for (const value of ["fix", "alpha"]) {
      const row = (await screen.findByDisplayValue(value)).parentElement!;
      await user.click(within(row).getByText("×"));
    }
    await user.click(screen.getByText("Update"));
    await waitFor(() => expect(mockUpdateTenant).toHaveBeenCalled());
    expect(mockUpdateTenant.mock.calls[0][1].pipelines.exports).toEqual([{ tasks: [" review"], callers: [" beta"] }]);
  });

  it("shows no task export while the feature is off", async () => {
    const user = userEvent.setup();
    mockParams = { name: "payments" };
    // The first read of the features can end after the read of the tenant, so the
    // form can hold a task export and no feature.
    mockGetTenant.mockResolvedValue(taskExportTenant);
    render(<TenantForm />);

    expect(await screen.findByDisplayValue("release/*")).toBeInTheDocument();
    expect(screen.getAllByLabelText("Export kind")).toHaveLength(1);
    expect(screen.queryByDisplayValue("review")).not.toBeInTheDocument();
    expect(screen.queryByText("Agent tasks")).not.toBeInTheDocument();
    expect(screen.queryByText(/task run/)).not.toBeInTheDocument();
    await user.click(screen.getByText("Update"));
    await waitFor(() => expect(mockUpdateTenant).toHaveBeenCalled());
    expect(mockUpdateTenant.mock.calls[0][1].pipelines.exports).toEqual(taskExportTenant.pipelines.exports);
  });

  it("keeps pipelines.retention on save", async () => {
    const user = userEvent.setup();
    mockParams = { name: "alpha-team" };
    mockGetTenant.mockResolvedValue({
      name: "alpha-team",
      members: ["alice"],
      namespaces: ["team-alpha"],
      roleRef: "developer",
      pipelines: {
        profile: "lts",
        agentNamespace: "team-alpha",
        retention: { runs: "30d", jobs: [{ job: "pr-*", runs: "7d" }] },
      },
    });

    render(<TenantForm />);
    await waitFor(() => {
      expect(screen.getByDisplayValue("alice")).toBeInTheDocument();
    });

    await user.click(screen.getByText("Update"));

    await waitFor(() => {
      expect(mockUpdateTenant).toHaveBeenCalled();
    });
    const body = mockUpdateTenant.mock.calls[0][1];
    expect(body.pipelines.retention).toEqual({ runs: "30d", jobs: [{ job: "pr-*", runs: "7d" }] });
  });

  it("keeps pipelines.members and standby on save", async () => {
    const user = userEvent.setup();
    mockParams = { name: "alpha-team" };
    mockGetTenant.mockResolvedValue({
      name: "alpha-team",
      members: ["alice"],
      namespaces: ["team-alpha"],
      roleRef: "developer",
      pipelines: {
        profile: "lts",
        agentNamespace: "team-alpha",
        members: 3,
        standby: 2,
      },
    });

    render(<TenantForm />);
    await waitFor(() => {
      expect(screen.getByDisplayValue("alice")).toBeInTheDocument();
    });

    await user.click(screen.getByText("Update"));

    await waitFor(() => {
      expect(mockUpdateTenant).toHaveBeenCalled();
    });
    const body = mockUpdateTenant.mock.calls[0][1];
    expect(body.pipelines.members).toBe(3);
    expect(body.pipelines.standby).toBe(2);
  });

  it("keeps the stored slot counts when the fields are cleared", async () => {
    const user = userEvent.setup();
    mockParams = { name: "alpha-team" };
    mockGetTenant.mockResolvedValue({
      name: "alpha-team",
      members: ["alice"],
      namespaces: ["team-alpha"],
      roleRef: "developer",
      pipelines: {
        profile: "lts",
        agentNamespace: "team-alpha",
        members: 3,
        standby: 2,
      },
    });

    render(<TenantForm />);
    await waitFor(() => {
      expect(screen.getByDisplayValue("alice")).toBeInTheDocument();
    });

    const activeSlots = screen.getByText("Active slots").nextElementSibling as HTMLInputElement;
    const standbyMembers = screen.getByText("Standby members").nextElementSibling as HTMLInputElement;
    await user.clear(activeSlots);
    await user.clear(standbyMembers);

    await user.click(screen.getByText("Update"));

    await waitFor(() => {
      expect(mockUpdateTenant).toHaveBeenCalled();
    });
    const body = mockUpdateTenant.mock.calls[0][1];
    expect(body.pipelines.members).toBe(3);
    expect(body.pipelines.standby).toBe(2);
  });

  it("sends edited slot counts", async () => {
    const user = userEvent.setup();
    mockParams = { name: "alpha-team" };
    mockGetTenant.mockResolvedValue({
      name: "alpha-team",
      members: ["alice"],
      namespaces: ["team-alpha"],
      roleRef: "developer",
      pipelines: {
        profile: "lts",
        agentNamespace: "team-alpha",
        members: 3,
        standby: 2,
      },
    });

    render(<TenantForm />);
    await waitFor(() => {
      expect(screen.getByDisplayValue("alice")).toBeInTheDocument();
    });

    const activeSlots = screen.getByText("Active slots").nextElementSibling as HTMLInputElement;
    await user.clear(activeSlots);
    await user.type(activeSlots, "5");

    await user.click(screen.getByText("Update"));

    await waitFor(() => {
      expect(mockUpdateTenant).toHaveBeenCalled();
    });
    const body = mockUpdateTenant.mock.calls[0][1];
    expect(body.pipelines.members).toBe(5);
  });

  it("rejects an out-of-range slot count", async () => {
    const user = userEvent.setup();
    mockParams = { name: "alpha-team" };
    mockGetTenant.mockResolvedValue({
      name: "alpha-team",
      members: ["alice"],
      namespaces: ["team-alpha"],
      roleRef: "developer",
      pipelines: {
        profile: "lts",
        agentNamespace: "team-alpha",
        members: 3,
      },
    });

    render(<TenantForm />);
    await waitFor(() => {
      expect(screen.getByDisplayValue("alice")).toBeInTheDocument();
    });

    const activeSlots = screen.getByText("Active slots").nextElementSibling as HTMLInputElement;
    await user.clear(activeSlots);
    await user.type(activeSlots, "0");

    await user.click(screen.getByText("Update"));

    expect(
      await screen.findByText("Active slots must be a whole number between 1 and 16"),
    ).toBeInTheDocument();
    expect(mockUpdateTenant).not.toHaveBeenCalled();
  });

  it("keeps concurrency limits on save", async () => {
    const user = userEvent.setup();
    mockParams = { name: "alpha-team" };
    mockGetTenant.mockResolvedValue({
      name: "alpha-team",
      members: ["alice"],
      namespaces: ["team-alpha"],
      roleRef: "developer",
      pipelines: {
        profile: "lts",
        agentNamespace: "team-alpha",
        concurrencyLimits: [{ name: "deploys", jobs: ["deploy/*"], max: 1 }],
      },
    });

    render(<TenantForm />);
    await waitFor(() => {
      expect(screen.getByDisplayValue("alice")).toBeInTheDocument();
    });

    await user.click(screen.getByText("Update"));

    await waitFor(() => {
      expect(mockUpdateTenant).toHaveBeenCalled();
    });
    const body = mockUpdateTenant.mock.calls[0][1];
    expect(body.pipelines.concurrencyLimits).toEqual([{ name: "deploys", jobs: ["deploy/*"], max: 1 }]);
  });

  it("omits pipelines when the tenant toggle stays off", async () => {
    const user = userEvent.setup();
    render(<TenantForm />);

    const nameInput = screen.getByText("Name").nextElementSibling as HTMLInputElement;
    await user.type(nameInput, "beta-tenant");
    await user.type(screen.getAllByPlaceholderText("Username")[0], "bob");
    await user.type(screen.getAllByPlaceholderText("Namespace")[0], "tenant-beta");

    await user.click(screen.getByText("Create"));

    await waitFor(() => {
      expect(mockCreateTenant).toHaveBeenCalled();
    });
    const body = mockCreateTenant.mock.calls[0][0];
    expect(body.pipelines).toBeUndefined();
  });

  it("renders the create form inside a card", () => {
    render(<TenantForm />);

    expect(screen.getByRole("heading", { name: "Create tenant" })).toBeInTheDocument();
    const nameInput = screen.getByText("Name").nextElementSibling as HTMLElement;
    expect(nameInput.closest('[class*="card"]')).not.toBeNull();
  });

  it("shows the pipelines status card after the form card on the edit view", async () => {
    mockParams = { name: "alpha-team" };
    mockGetTenant.mockResolvedValue({
      name: "alpha-team",
      members: ["alice"],
      namespaces: ["team-alpha"],
      roleRef: "developer",
      pipelines: { profile: "lts-2.479", agentNamespace: "team-alpha" },
      placement: { cluster: "core", cell: "cell-lts-0", cellNamespace: "varroa-cells", generation: 2 },
      conditions: [{ type: "Placed", status: "True", reason: "TenantPlaced" }],
    });

    render(<TenantForm />);

    const status = await screen.findByText("Pipelines status");
    const updateButton = screen.getByRole("button", { name: "Update" });
    const statusCard = status.closest('[class*="card"]');
    expect(statusCard).not.toBeNull();
    expect(statusCard!.contains(updateButton)).toBe(false);
  });

  it("An admin lists a ServiceAccount", async () => {
    const user = userEvent.setup();
    render(<TenantForm />);

    const nameInput = screen.getByText("Name").nextElementSibling as HTMLInputElement;
    await user.type(nameInput, "alpha-team");
    await user.type(screen.getAllByPlaceholderText("Username")[0], "alice");
    await user.type(screen.getAllByPlaceholderText("Namespace")[0], "team-alpha");

    await user.click(screen.getByLabelText(/Pipelines tenant/));
    await user.type(screen.getByPlaceholderText("JenkinsVersionProfile name"), "lts-2.479");
    await user.selectOptions(screen.getByText("Select a namespace").closest("select")!, "team-alpha");
    await user.type(screen.getByPlaceholderText("ServiceAccount name"), "deployer");

    await user.click(screen.getByText("Create"));

    await waitFor(() => {
      expect(mockCreateTenant).toHaveBeenCalled();
    });
    const body = mockCreateTenant.mock.calls[0][0];
    expect(body.pipelines.serviceAccounts).toEqual(["deployer"]);
  });

  it("An edit of another field keeps the list", async () => {
    const user = userEvent.setup();
    mockParams = { name: "alpha-team" };
    mockGetTenant.mockResolvedValue({
      name: "alpha-team",
      members: ["alice"],
      namespaces: ["team-alpha"],
      roleRef: "developer",
      pipelines: {
        profile: "lts",
        agentNamespace: "team-alpha",
        serviceAccounts: ["deployer"],
      },
    });

    render(<TenantForm />);
    await waitFor(() => {
      expect(screen.getByDisplayValue("alice")).toBeInTheDocument();
    });

    const profile = screen.getByDisplayValue("lts");
    await user.clear(profile);
    await user.type(profile, "lts-2.479");

    await user.click(screen.getByText("Update"));

    await waitFor(() => {
      expect(mockUpdateTenant).toHaveBeenCalled();
    });
    const body = mockUpdateTenant.mock.calls[0][1];
    expect(body.pipelines.profile).toBe("lts-2.479");
    expect(body.pipelines.serviceAccounts).toEqual(["deployer"]);
  });

  it("shows the message of a refused ServiceAccount list", async () => {
    const user = userEvent.setup();
    mockParams = { name: "alpha-team" };
    mockGetTenant.mockResolvedValue({
      name: "alpha-team",
      members: ["alice"],
      namespaces: ["team-alpha"],
      roleRef: "developer",
      pipelines: {
        profile: "lts",
        agentNamespace: "team-alpha",
        serviceAccounts: ["deployer"],
      },
    });
    mockUpdateTenant.mockRejectedValueOnce(new ApiError(400, "pipelines.serviceAccounts[0] is invalid"));

    render(<TenantForm />);
    await waitFor(() => {
      expect(screen.getByDisplayValue("alice")).toBeInTheDocument();
    });

    await user.click(screen.getByText("Update"));

    expect(await screen.findByText("pipelines.serviceAccounts[0] is invalid")).toBeInTheDocument();
  });
});
