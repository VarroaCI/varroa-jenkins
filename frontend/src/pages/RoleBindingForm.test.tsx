import { describe, it, expect, vi, beforeEach } from "vitest";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import RoleBindingForm from "./RoleBindingForm";
import { ApiError } from "../hooks/useApi";
import { renderWithProviders } from "../test/render-utils";
import { createRole, createRoleBinding } from "../test/factories";
import type { VarroaRoleBindingScope } from "../types";

const mockNavigate = vi.fn();
const mockParams: { name?: string } = {};
vi.mock("react-router-dom", async () => {
  const actual = await vi.importActual("react-router-dom");
  return { ...actual, useNavigate: () => mockNavigate, useParams: () => mockParams };
});

const mockListRoles = vi.fn();
const mockGetRoleBinding = vi.fn();
const mockCreateRoleBinding = vi.fn();
const mockUpdateRoleBinding = vi.fn();
const mockListTenants = vi.fn().mockResolvedValue([]);
const mockListPipelines = vi.fn().mockResolvedValue({
  items: [],
  runningNow: [],
  tenantFolder: "",
  truncated: false,
});
vi.mock("../api/client", () => ({
  listRoles: (...args: unknown[]) => mockListRoles(...args),
  getRoleBinding: (...args: unknown[]) => mockGetRoleBinding(...args),
  createRoleBinding: (...args: unknown[]) => mockCreateRoleBinding(...args),
  updateRoleBinding: (...args: unknown[]) => mockUpdateRoleBinding(...args),
  listTenants: (...args: unknown[]) => mockListTenants(...args),
  listPipelines: (...args: unknown[]) => mockListPipelines(...args),
}));

vi.mock("../context/AuthContext", () => ({
  useAuth: () => ({ permissions: {} }),
  AuthProvider: ({ children }: { children: React.ReactNode }) => children,
}));

const availableRoles = [
  createRole({ metadata: { name: "varroa:admin" } }),
  createRole({ metadata: { name: "varroa:viewer" } }),
];

const existingBinding = createRoleBinding({
  metadata: { name: "my-binding" },
  spec: {
    subjects: [{ kind: "User", name: "alice" }],
    roleRef: "varroa:admin",
    scope: { namespaces: ["team-a"], controllerSelector: { matchLabels: { tenant: "frontend" } } },
  },
});

// Helper: labels are siblings to their input elements (no htmlFor).
function getNameInput(): HTMLInputElement {
  return screen.getByText("Name").nextElementSibling as HTMLInputElement;
}

describe("RoleBindingForm — create mode", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockParams.name = undefined;
    mockListRoles.mockResolvedValue({ items: availableRoles });
  });

  it("renders create heading and form fields", async () => {
    renderWithProviders(<RoleBindingForm />);
    await waitFor(() => {
      expect(screen.getByText("Create Varroa role binding")).toBeInTheDocument();
    });
    expect(getNameInput()).toBeInTheDocument();
    expect(screen.getByText("Subjects")).toBeInTheDocument();
    expect(screen.getByText("Role")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save" })).toBeInTheDocument();
  });

  it("has name field editable and required", async () => {
    renderWithProviders(<RoleBindingForm />);
    await waitFor(() => {
      expect(screen.getByText("Create Varroa role binding")).toBeInTheDocument();
    });
    const nameInput = getNameInput();
    expect(nameInput).not.toBeDisabled();
    expect(nameInput).toHaveAttribute("required");
  });

  it("submits and navigates to /rolebindings on create", async () => {
    mockCreateRoleBinding.mockResolvedValueOnce({});
    const user = userEvent.setup();
    renderWithProviders(<RoleBindingForm />);

    await waitFor(() => {
      expect(screen.getByText("Create Varroa role binding")).toBeInTheDocument();
    });

    await user.type(getNameInput(), "new-binding");
    // Fill in subject name
    const subjectInputs = screen.getAllByPlaceholderText("Subject name");
    await user.type(subjectInputs[0], "dev-tenant");
    // Select role
    await user.selectOptions(screen.getAllByRole("combobox")[1], "varroa:admin");

    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(mockCreateRoleBinding).toHaveBeenCalledWith(
        expect.objectContaining({
          metadata: expect.objectContaining({ name: "new-binding" }),
        }),
      );
      expect(mockNavigate).toHaveBeenCalledWith("/access/role-bindings");
    });
  });

  it("shows error on create failure", async () => {
    mockCreateRoleBinding.mockRejectedValueOnce(new Error("Validation error"));
    const user = userEvent.setup();
    renderWithProviders(<RoleBindingForm />);

    await waitFor(() => {
      expect(screen.getByText("Create Varroa role binding")).toBeInTheDocument();
    });

    await user.type(getNameInput(), "fail-binding");
    // Fill required fields so form submits
    const subjectInputs = screen.getAllByPlaceholderText("Subject name");
    await user.type(subjectInputs[0], "test-user");
    await user.selectOptions(screen.getAllByRole("combobox")[1], "varroa:admin");
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(screen.getByText("Validation error")).toBeInTheDocument();
    });
  });

  it("shows the conflict message on a create over an existing name", async () => {
    mockCreateRoleBinding.mockRejectedValueOnce(new ApiError(409, "x", { error: "already exists" }));
    const user = userEvent.setup();
    renderWithProviders(<RoleBindingForm />);

    await waitFor(() => {
      expect(screen.getByText("Create Varroa role binding")).toBeInTheDocument();
    });

    await user.type(getNameInput(), "fail-binding");
    // Fill required fields so form submits
    const subjectInputs = screen.getAllByPlaceholderText("Subject name");
    await user.type(subjectInputs[0], "test-user");
    await user.selectOptions(screen.getAllByRole("combobox")[1], "varroa:admin");
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(screen.getByText("A role binding with this name already exists.")).toBeInTheDocument();
    });
  });

  it("navigates to /rolebindings on Cancel", async () => {
    const user = userEvent.setup();
    renderWithProviders(<RoleBindingForm />);

    await waitFor(() => {
      expect(screen.getByText("Create Varroa role binding")).toBeInTheDocument();
    });

    await user.click(screen.getByRole("button", { name: "Cancel" }));
    expect(mockNavigate).toHaveBeenCalledWith("/access/role-bindings");
  });

  it("allows adding and removing subjects", async () => {
    const user = userEvent.setup();
    renderWithProviders(<RoleBindingForm />);

    await waitFor(() => {
      expect(screen.getByText("Create Varroa role binding")).toBeInTheDocument();
    });

    // One subject row by default
    expect(screen.getAllByPlaceholderText("Subject name").length).toBe(1);

    // Add another subject
    await user.click(screen.getByText("+ Add subject"));
    expect(screen.getAllByPlaceholderText("Subject name").length).toBe(2);

    // Remove the first subject row
    const removeButtons = screen.getAllByText("×");
    await user.click(removeButtons[0]);
    // Still has at least 1 row (component keeps at least 1)
    expect(screen.getAllByPlaceholderText("Subject name").length).toBeGreaterThanOrEqual(1);
  });

  it("allows expanding scope section and adding labels", async () => {
    const user = userEvent.setup();
    renderWithProviders(<RoleBindingForm />);

    await waitFor(() => {
      expect(screen.getByText("Create Varroa role binding")).toBeInTheDocument();
    });

    // Scope is collapsed by default
    expect(screen.queryByPlaceholderText("namespace-a, namespace-b")).not.toBeInTheDocument();

    // Expand scope
    await user.click(screen.getByText(/Scope/));
    expect(screen.getByPlaceholderText("namespace-a, namespace-b")).toBeInTheDocument();

    // Add a label
    await user.click(screen.getByText("+ Add label"));
    const labelKeys = screen.getAllByPlaceholderText("Key");
    expect(labelKeys.length).toBe(1);
    await user.type(labelKeys[0], "env");
    const labelValues = screen.getAllByPlaceholderText("Value");
    await user.type(labelValues[0], "prod");
  });
});

describe("RoleBindingForm — the version of the read", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockParams.name = "my-binding";
    mockListRoles.mockResolvedValue({ items: availableRoles });
  });

  it("sends the resourceVersion and labels of the read on an update", async () => {
    mockGetRoleBinding.mockResolvedValueOnce(
      createRoleBinding({
        metadata: { name: "my-binding", resourceVersion: "9", labels: { owner: "ops" } },
        spec: { subjects: [{ kind: "User", name: "alice" }], roleRef: "varroa:admin" },
      }),
    );
    mockUpdateRoleBinding.mockResolvedValueOnce({});
    const user = userEvent.setup();
    renderWithProviders(<RoleBindingForm />);

    await waitFor(() => {
      expect(screen.getByText("Edit Varroa role binding: my-binding")).toBeInTheDocument();
    });
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(mockUpdateRoleBinding).toHaveBeenCalledTimes(1);
    });
    const body = mockUpdateRoleBinding.mock.calls[0][1];
    expect(body.metadata).toEqual(
      expect.objectContaining({ name: "my-binding", resourceVersion: "9", labels: { owner: "ops" } }),
    );
    expect(body.status).toBeUndefined();
  });

  it("shows the conflict note when another writer changed the binding", async () => {
    mockGetRoleBinding.mockResolvedValueOnce(
      createRoleBinding({
        metadata: { name: "my-binding", resourceVersion: "9" },
        spec: { subjects: [{ kind: "User", name: "alice" }], roleRef: "varroa:admin" },
      }),
    );
    mockUpdateRoleBinding.mockRejectedValueOnce(new ApiError(409, "conflict"));
    const user = userEvent.setup();
    renderWithProviders(<RoleBindingForm />);

    await waitFor(() => {
      expect(screen.getByText("Edit Varroa role binding: my-binding")).toBeInTheDocument();
    });
    await user.click(screen.getByRole("button", { name: "Save" }));

    expect(
      await screen.findByText(/Another user or tool changed this role binding after you opened it/),
    ).toBeInTheDocument();
    expect(mockNavigate).not.toHaveBeenCalled();
  });
});

describe("RoleBindingForm — edit mode", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockParams.name = "my-binding";
    mockListRoles.mockResolvedValue({ items: availableRoles });
    mockGetRoleBinding.mockResolvedValue(existingBinding);
  });

  it("renders edit heading and pre-fills fields", async () => {
    renderWithProviders(<RoleBindingForm />);
    await waitFor(() => {
      expect(screen.getByText("Edit Varroa role binding: my-binding")).toBeInTheDocument();
    });

    const nameInput = getNameInput();
    expect(nameInput).toBeDisabled();
    expect(nameInput).toHaveValue("my-binding");

    // Subject pre-filled
    expect(screen.getByDisplayValue("alice")).toBeInTheDocument();

    // Role ref pre-filled
    expect(screen.getByDisplayValue("varroa:admin")).toBeInTheDocument();
  });

  it("submits update and navigates to /rolebindings", async () => {
    mockUpdateRoleBinding.mockResolvedValueOnce({});
    const user = userEvent.setup();
    renderWithProviders(<RoleBindingForm />);

    await waitFor(() => {
      expect(screen.getByText("Edit Varroa role binding: my-binding")).toBeInTheDocument();
    });

    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(mockUpdateRoleBinding).toHaveBeenCalledWith(
        "my-binding",
        expect.objectContaining({
          metadata: expect.objectContaining({ name: "my-binding" }),
        }),
      );
      expect(mockNavigate).toHaveBeenCalledWith("/access/role-bindings");
    });
  });

  it("loads scope data in edit mode", async () => {
    renderWithProviders(<RoleBindingForm />);

    await waitFor(() => {
      expect(screen.getByText("Edit Varroa role binding: my-binding")).toBeInTheDocument();
    });

    // Expand scope section
    const user = userEvent.setup();
    await user.click(screen.getByText(/Scope/));

    expect(screen.getByDisplayValue("team-a")).toBeInTheDocument();
  });
});

describe("RoleBindingForm — the tenants dimension", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockParams.name = "my-binding";
    mockListRoles.mockResolvedValue({ items: availableRoles });
    mockListTenants.mockResolvedValue([]);
    mockListPipelines.mockResolvedValue({
      items: [],
      runningNow: [],
      tenantFolder: "",
      truncated: false,
    });
  });

  it("disables the tenants control and states why while a namespace is set", async () => {
    mockGetRoleBinding.mockResolvedValue(existingBinding);
    const user = userEvent.setup();
    renderWithProviders(<RoleBindingForm />);
    await waitFor(() => {
      expect(screen.getByText("Edit Varroa role binding: my-binding")).toBeInTheDocument();
    });

    await user.click(screen.getByText(/Scope/));
    expect(screen.getByRole("button", { name: "+ Add tenant" })).toBeDisabled();
    expect(screen.getByText(/Clear the namespaces and the selector labels/)).toBeInTheDocument();
  });

  it("preserves a stored controllerSelector matchExpressions entry", async () => {
    mockGetRoleBinding.mockResolvedValue(
      createRoleBinding({
        metadata: { name: "my-binding" },
        spec: {
          subjects: [{ kind: "User", name: "alice" }],
          roleRef: "varroa:admin",
          scope: {
            controllerSelector: {
              matchLabels: { tenant: "frontend" },
              matchExpressions: [{ key: "tier", operator: "In", values: ["gold"] }],
            },
          },
        },
      }),
    );
    mockUpdateRoleBinding.mockResolvedValueOnce({});
    const user = userEvent.setup();
    renderWithProviders(<RoleBindingForm />);
    await waitFor(() => {
      expect(screen.getByText("Edit Varroa role binding: my-binding")).toBeInTheDocument();
    });

    await user.type(screen.getAllByPlaceholderText("Subject name")[0], "-2");
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(mockUpdateRoleBinding).toHaveBeenCalled();
    });
    const sent = mockUpdateRoleBinding.mock.calls[0][1];
    expect(sent.spec.scope.controllerSelector.matchExpressions).toEqual([
      { key: "tier", operator: "In", values: ["gold"] },
    ]);
  });

  it("preserves an untouched tenant scope across an edit", async () => {
    mockGetRoleBinding.mockResolvedValue(
      createRoleBinding({
        metadata: { name: "my-binding" },
        spec: {
          subjects: [{ kind: "User", name: "alice" }],
          roleRef: "varroa:admin",
          scope: { tenants: [{ name: "payments", jobs: ["release/*"] }] },
        },
      }),
    );
    mockUpdateRoleBinding.mockResolvedValueOnce({});
    const user = userEvent.setup();
    renderWithProviders(<RoleBindingForm />);
    await waitFor(() => {
      expect(screen.getByText("Edit Varroa role binding: my-binding")).toBeInTheDocument();
    });

    await user.selectOptions(screen.getAllByRole("combobox")[1], "varroa:viewer");
    await user.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(mockUpdateRoleBinding).toHaveBeenCalled();
    });
    const sent = mockUpdateRoleBinding.mock.calls[0][1];
    expect(sent.spec.scope.tenants).toEqual([{ name: "payments", jobs: ["release/*"] }]);
    expect(sent.spec.roleRef).toBe("varroa:viewer");
  });

  it("shows the read-only hive federation table and never sends status", async () => {
    mockGetRoleBinding.mockResolvedValue({
      ...existingBinding,
      status: {
        observedGeneration: 1,
        federation: [
          { cluster: "member-c", state: "federated", reason: "Federated", message: "JenkinsRoleBinding varroa-fed-x", lastTransitionTime: "2026-09-27T12:00:00Z" },
          { cluster: "edge", state: "failed", reason: "HiveUnavailable", message: "offline", lastTransitionTime: "2026-09-27T12:00:00Z" },
        ],
      },
    });
    mockUpdateRoleBinding.mockResolvedValueOnce({});
    const user = userEvent.setup();
    renderWithProviders(<RoleBindingForm />);

    await waitFor(() => {
      expect(screen.getByText("Hive federation")).toBeInTheDocument();
    });
    expect(screen.getByText("edge")).toBeInTheDocument();
    expect(screen.getByText("HiveUnavailable")).toBeInTheDocument();
    expect(screen.getByText("offline")).toBeInTheDocument();
    expect(screen.getByText("failed")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(mockUpdateRoleBinding).toHaveBeenCalled());
    expect(mockUpdateRoleBinding.mock.calls[0][1].status).toBeUndefined();
  });

  it("states that no hive reports a binding with no status", async () => {
    mockGetRoleBinding.mockResolvedValue(existingBinding);
    renderWithProviders(<RoleBindingForm />);
    await waitFor(() => {
      expect(screen.getByText(/No hive reports this binding/)).toBeInTheDocument();
    });
  });
});

describe("RoleBindingForm — controller selector match expressions", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockParams.name = "my-binding";
    mockListRoles.mockResolvedValue({ items: availableRoles });
    mockListTenants.mockResolvedValue([]);
    mockListPipelines.mockResolvedValue({
      items: [],
      runningNow: [],
      tenantFolder: "",
      truncated: false,
    });
    mockUpdateRoleBinding.mockResolvedValue({});
  });

  async function openEditWith(scope: VarroaRoleBindingScope) {
    mockGetRoleBinding.mockResolvedValue(
      createRoleBinding({
        metadata: { name: "my-binding" },
        spec: { subjects: [{ kind: "User", name: "alice" }], roleRef: "varroa:admin", scope },
      }),
    );
    renderWithProviders(<RoleBindingForm />);
    await waitFor(() => {
      expect(screen.getByText("Edit Varroa role binding: my-binding")).toBeInTheDocument();
    });
    return userEvent.setup();
  }

  it("lists stored match expressions read-only with a note", async () => {
    const user = await openEditWith({
      controllerSelector: {
        matchExpressions: [
          { key: "tier", operator: "In", values: ["gold", "silver"] },
          { key: "env", operator: "Exists" },
        ],
      },
    });
    await user.click(screen.getByText(/Scope/));
    expect(screen.getByText("Controller selector expressions")).toBeInTheDocument();
    expect(screen.getByText("tier In (gold, silver)")).toBeInTheDocument();
    expect(screen.getByText("env Exists")).toBeInTheDocument();
    expect(screen.getByText(/A save keeps these expressions/)).toBeInTheDocument();
    expect(screen.getByText(/The stored selector expressions still narrow this binding/)).toBeInTheDocument();
    expect(screen.queryByDisplayValue(/gold/)).not.toBeInTheDocument();
  });

  it("shows no expression list for a binding without match expressions", async () => {
    const user = await openEditWith({
      namespaces: ["team-a"],
      controllerSelector: { matchLabels: { tenant: "frontend" } },
    });
    await user.click(screen.getByText(/Scope/));
    expect(screen.queryByText("Controller selector expressions")).not.toBeInTheDocument();
    expect(screen.getByText("Leave empty for cluster-wide scope.")).toBeInTheDocument();
  });

  it("disables the tenants control for an expressions-only scope and states why", async () => {
    const user = await openEditWith({
      controllerSelector: { matchExpressions: [{ key: "tier", operator: "Exists" }] },
    });
    await user.click(screen.getByText(/Scope/));
    expect(screen.getByRole("button", { name: "+ Add tenant" })).toBeDisabled();
    expect(screen.getByText(/This binding has stored selector expressions/)).toBeInTheDocument();
    expect(screen.queryByText(/Clear the namespaces and the selector labels/)).not.toBeInTheDocument();
  });

  it("keeps an expressions-only selector on a save and does not widen the binding", async () => {
    const scope: VarroaRoleBindingScope = {
      controllerSelector: { matchExpressions: [{ key: "tier", operator: "Exists" }] },
    };
    const user = await openEditWith(scope);
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => {
      expect(mockUpdateRoleBinding).toHaveBeenCalled();
    });
    expect(mockUpdateRoleBinding.mock.calls[0][1].spec.scope).toEqual(scope);
  });

  it("keeps match expressions when the user removes every selector label", async () => {
    const user = await openEditWith({
      controllerSelector: {
        matchLabels: { tier: "prod" },
        matchExpressions: [{ key: "env", operator: "In", values: ["qa"] }],
      },
    });
    await user.click(screen.getByText(/Scope/));
    const row = screen.getByDisplayValue("prod").closest("div")!;
    await user.click(within(row).getByRole("button", { name: "×" }));
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => {
      expect(mockUpdateRoleBinding).toHaveBeenCalled();
    });
    expect(mockUpdateRoleBinding.mock.calls[0][1].spec.scope).toEqual({
      controllerSelector: { matchExpressions: [{ key: "env", operator: "In", values: ["qa"] }] },
    });
  });
});

describe("RoleBindingForm — a stored scope that names no part", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockParams.name = "my-binding";
    mockListRoles.mockResolvedValue({ items: availableRoles });
    mockListTenants.mockResolvedValue([]);
    mockListPipelines.mockResolvedValue({
      items: [],
      runningNow: [],
      tenantFolder: "",
      truncated: false,
    });
    mockUpdateRoleBinding.mockResolvedValue({});
  });

  async function openEditWith(scope: VarroaRoleBindingScope) {
    mockGetRoleBinding.mockResolvedValue(
      createRoleBinding({
        metadata: { name: "my-binding" },
        spec: { subjects: [{ kind: "User", name: "alice" }], roleRef: "varroa:admin", scope },
      }),
    );
    renderWithProviders(<RoleBindingForm />);
    await waitFor(() => {
      expect(screen.getByText("Edit Varroa role binding: my-binding")).toBeInTheDocument();
    });
    return userEvent.setup();
  }

  it.each([
    { label: "an empty scope", scope: {} },
    { label: "an empty namespaces list", scope: { namespaces: [] } },
    { label: "an empty controller selector", scope: { controllerSelector: {} } },
    {
      label: "a controller selector of empty lists",
      scope: { controllerSelector: { matchLabels: {}, matchExpressions: [] } },
    },
  ])("refuses the save and does not widen the binding for $label", async ({ scope }) => {
    const user = await openEditWith(scope as VarroaRoleBindingScope);
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText(/names no namespace, label, expression, or tenant/)).toBeInTheDocument();
    expect(mockUpdateRoleBinding).not.toHaveBeenCalled();
  });

  it("saves a stored empty scope once the user names a namespace", async () => {
    const user = await openEditWith({});
    await user.click(screen.getByText(/Scope/));
    await user.type(screen.getByPlaceholderText("namespace-a, namespace-b"), "team-a");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => {
      expect(mockUpdateRoleBinding).toHaveBeenCalled();
    });
    expect(mockUpdateRoleBinding.mock.calls[0][1].spec.scope).toEqual({ namespaces: ["team-a"] });
  });

  it("removes a scope that names a part when the user clears every field", async () => {
    const user = await openEditWith({ namespaces: ["team-a"] });
    await user.click(screen.getByText(/Scope/));
    await user.clear(screen.getByPlaceholderText("namespace-a, namespace-b"));
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => {
      expect(mockUpdateRoleBinding).toHaveBeenCalled();
    });
    expect(mockUpdateRoleBinding.mock.calls[0][1].spec.scope).toBeUndefined();
  });
});
