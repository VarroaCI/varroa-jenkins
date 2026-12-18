import { describe, it, expect, vi, beforeEach } from "vitest";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import RoleBindings from "./RoleBindings";
import { renderWithProviders } from "../test/render-utils";
import { createRoleBinding } from "../test/factories";
import type { VarroaRoleBindingScope } from "../types";
import { ApiError } from "../hooks/useApi";

const mockNavigate = vi.fn();
vi.mock("react-router-dom", async () => {
  const actual = await vi.importActual("react-router-dom");
  return { ...actual, useNavigate: () => mockNavigate };
});

const mockListRoleBindings = vi.fn();
const mockDeleteRoleBinding = vi.fn();
vi.mock("../api/client", () => ({
  listRoleBindings: (...args: unknown[]) => mockListRoleBindings(...args),
  deleteRoleBinding: (...args: unknown[]) => mockDeleteRoleBinding(...args),
}));

vi.mock("../context/AuthContext", () => ({
  useAuth: () => ({ permissions: { global: {}, scopes: [] } }),
  AuthProvider: ({ children }: { children: React.ReactNode }) => children,
}));

vi.mock("../hooks/usePermissions", () => ({
  canDoGlobal: () => true,
}));

const clusterWideBinding = createRoleBinding({
  metadata: { name: "cluster-binding" },
  spec: { subjects: [{ kind: "User", name: "alice" }], roleRef: "varroa:admin" },
});

const scopedBinding = createRoleBinding({
  metadata: { name: "ns-binding" },
  spec: {
    subjects: [{ kind: "Group", name: "developers" }, { kind: "User", name: "bob" }],
    roleRef: "varroa:operator",
    scope: { namespaces: ["team-a", "team-b"] },
  },
});

describe("RoleBindings", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockListRoleBindings.mockResolvedValue({ items: [clusterWideBinding, scopedBinding] });
  });

  it("shows loading state", () => {
    mockListRoleBindings.mockReturnValue(new Promise(() => {}));
    renderWithProviders(<RoleBindings />);
    expect(screen.getByText("Loading role bindings...")).toBeInTheDocument();
  });

  it("shows error state", async () => {
    mockListRoleBindings.mockRejectedValue(new Error("Server error"));
    renderWithProviders(<RoleBindings />);
    await waitFor(() => {
      expect(screen.getByText(/Failed to load/)).toBeInTheDocument();
    });
    expect(screen.getByText(/Server error/)).toBeInTheDocument();
  });

  it("shows empty state", async () => {
    mockListRoleBindings.mockResolvedValue({ items: [] });
    renderWithProviders(<RoleBindings />);
    await waitFor(() => {
      expect(screen.getByText("No role bindings found.")).toBeInTheDocument();
    });
  });

  it("renders page heading", () => {
    renderWithProviders(<RoleBindings />);
    expect(screen.getByText("Varroa Role Bindings")).toBeInTheDocument();
  });

  it("renders table with name, subjects, role ref, and scope", async () => {
    renderWithProviders(<RoleBindings />);
    await waitFor(() => {
      expect(screen.getByText("cluster-binding")).toBeInTheDocument();
      expect(screen.getByText("ns-binding")).toBeInTheDocument();
    });
    // Subjects
    expect(screen.getByText("User:alice")).toBeInTheDocument();
    expect(screen.getByText("Group:developers, User:bob")).toBeInTheDocument();
    // Role refs
    expect(screen.getByText("varroa:admin")).toBeInTheDocument();
    expect(screen.getByText("varroa:operator")).toBeInTheDocument();
    // Scope — the filter chip also contains "Cluster-wide" text, so use getAllByText
    expect(screen.getAllByText("Cluster-wide").length).toBeGreaterThanOrEqual(1);
    expect(screen.getByText("ns:team-a,team-b")).toBeInTheDocument();
  });

  it('navigates to /rolebindings/create on "＋ New role binding" click', async () => {
    const user = userEvent.setup();
    renderWithProviders(<RoleBindings />);
    await waitFor(() => {
      expect(screen.getByText("cluster-binding")).toBeInTheDocument();
    });
    await user.click(screen.getByText("＋ New role binding"));
    expect(mockNavigate).toHaveBeenCalledWith("/access/role-bindings/create");
  });

  it("navigates to edit page for each binding", async () => {
    const user = userEvent.setup();
    renderWithProviders(<RoleBindings />);
    await waitFor(() => {
      expect(screen.getByText("cluster-binding")).toBeInTheDocument();
    });
    const editButtons = screen.getAllByText("Edit");
    await user.click(editButtons[0]);
    expect(mockNavigate).toHaveBeenCalledWith(expect.stringContaining("/edit"));
  });

  it("shows delete confirmation and executes deletion", async () => {
    mockDeleteRoleBinding.mockResolvedValueOnce(undefined);
    const user = userEvent.setup();
    renderWithProviders(<RoleBindings />);
    await waitFor(() => {
      expect(screen.getByText("cluster-binding")).toBeInTheDocument();
    });

    await user.click(screen.getAllByText("Delete")[0]);

    expect(screen.getByText("Delete role binding")).toBeInTheDocument();
    expect(screen.getByText(/This cannot be undone/)).toBeInTheDocument();

    const cancelBtn = screen.getByRole("button", { name: "Cancel" });
    const confirmBtn = within(cancelBtn.parentElement!).getByText("Delete");
    await user.click(confirmBtn);

    await waitFor(() => {
      expect(mockDeleteRoleBinding).toHaveBeenCalledWith("cluster-binding");
    });
  });

  it("filters bindings by scope (Cluster-wide / Scoped)", async () => {
    const user = userEvent.setup();
    renderWithProviders(<RoleBindings />);
    await waitFor(() => {
      expect(screen.getByText("cluster-binding")).toBeInTheDocument();
      expect(screen.getByText("ns-binding")).toBeInTheDocument();
    });

    // Filter by "Scoped"
    await user.click(screen.getByText("Scoped"));
    expect(screen.queryByText("cluster-binding")).not.toBeInTheDocument();
    expect(screen.getByText("ns-binding")).toBeInTheDocument();
  });

  it("a delete answered 404 removes the row and says the Role binding does not exist", async () => {
    const user = userEvent.setup();
    mockDeleteRoleBinding.mockRejectedValueOnce(new ApiError(404, "This page does not exist.", { error: "role binding not found" }));
    renderWithProviders(<RoleBindings />);
    await waitFor(() => {
      expect(screen.getByText("cluster-binding")).toBeInTheDocument();
    });

    await user.click(screen.getAllByText("Delete")[0]);
    const cancelBtn = screen.getByRole("button", { name: "Cancel" });
    await user.click(within(cancelBtn.parentElement!).getByText("Delete"));

    await waitFor(() => {
      expect(screen.queryByText("cluster-binding")).not.toBeInTheDocument();
      expect(screen.getByText('Role binding "cluster-binding" does not exist. Another user or process deleted it.')).toBeInTheDocument();
    });
  });
});

describe("RoleBindings — a tenant scope", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("names a tenant scope, and does not label it cluster-wide", async () => {
    mockListRoleBindings.mockResolvedValue({
      items: [
        createRoleBinding({
          metadata: { name: "tenant-binding" },
          spec: {
            subjects: [{ kind: "Group", name: "payments-devs" }],
            roleRef: "varroa:developer",
            scope: { tenants: [{ name: "payments" }] },
          },
        }),
      ],
    });
    renderWithProviders(<RoleBindings />);
    await waitFor(() => {
      expect(screen.getByText("tenant:payments")).toBeInTheDocument();
    });
    const row = screen.getByText("tenant-binding").parentElement!;
    expect(within(row).queryByText("Cluster-wide")).not.toBeInTheDocument();
  });

  it("names the entry's job patterns in their stored order", async () => {
    mockListRoleBindings.mockResolvedValue({
      items: [
        createRoleBinding({
          metadata: { name: "tenant-binding" },
          spec: {
            subjects: [{ kind: "Group", name: "payments-devs" }],
            roleRef: "varroa:developer",
            scope: { tenants: [{ name: "payments", jobs: ["release/*", "build/**"] }] },
          },
        }),
      ],
    });
    renderWithProviders(<RoleBindings />);
    await waitFor(() => {
      expect(screen.getByText("tenant:payments jobs:release/*,build/**")).toBeInTheDocument();
    });
  });

  it("summarizes hive federation per binding", async () => {
    const reported = createRoleBinding({
      metadata: { name: "reported-binding" },
      spec: { subjects: [{ kind: "User", name: "carol" }], roleRef: "varroa:viewer" },
      status: {
        federation: [
          { cluster: "a", state: "federated", lastTransitionTime: "2026-09-27T12:00:00Z" },
          { cluster: "b", state: "federated", lastTransitionTime: "2026-09-27T12:00:00Z" },
          { cluster: "c", state: "failed", reason: "HiveUnavailable", lastTransitionTime: "2026-09-27T12:00:00Z" },
        ],
      },
    });
    mockListRoleBindings.mockResolvedValue({ items: [reported, clusterWideBinding] });
    renderWithProviders(<RoleBindings />);
    await waitFor(() => {
      expect(screen.getByText("reported-binding")).toBeInTheDocument();
    });
    expect(screen.getByText("Hive federation")).toBeInTheDocument();
    expect(screen.getByText("1 failed")).toBeInTheDocument();
    expect(screen.getByText("2 federated")).toBeInTheDocument();
    expect(screen.getByText("Not reported")).toBeInTheDocument();
  });
});

describe("RoleBindings — a selector of match expressions", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  const exists = { key: "tier", operator: "Exists" as const };

  it("labels an expressions-only selector Selector, not Cluster-wide", async () => {
    mockListRoleBindings.mockResolvedValue({
      items: [
        createRoleBinding({
          metadata: { name: "expr-binding" },
          spec: {
            subjects: [{ kind: "Group", name: "ops" }],
            roleRef: "varroa:viewer",
            scope: { controllerSelector: { matchExpressions: [exists] } },
          },
        }),
      ],
    });
    renderWithProviders(<RoleBindings />);
    await screen.findByText("expr-binding");
    const row = screen.getByText("expr-binding").parentElement!;
    expect(within(row).getByText("Selector")).toBeInTheDocument();
    expect(within(row).queryByText("Cluster-wide")).not.toBeInTheDocument();
  });

  it("names a namespace beside an expressions-only selector", async () => {
    mockListRoleBindings.mockResolvedValue({
      items: [
        createRoleBinding({
          metadata: { name: "ns-expr-binding" },
          spec: {
            subjects: [{ kind: "Group", name: "ops" }],
            roleRef: "varroa:viewer",
            scope: { namespaces: ["team-a"], controllerSelector: { matchExpressions: [exists] } },
          },
        }),
      ],
    });
    renderWithProviders(<RoleBindings />);
    await screen.findByText("ns-expr-binding");
    const row = screen.getByText("ns-expr-binding").parentElement!;
    expect(within(row).getByText("ns:team-a Selector")).toBeInTheDocument();
  });

  it("keeps the label summary for a selector that also holds expressions", async () => {
    mockListRoleBindings.mockResolvedValue({
      items: [
        createRoleBinding({
          metadata: { name: "both-binding" },
          spec: {
            subjects: [{ kind: "Group", name: "ops" }],
            roleRef: "varroa:viewer",
            scope: {
              controllerSelector: {
                matchLabels: { tier: "prod" },
                matchExpressions: [{ key: "env", operator: "In", values: ["qa"] }],
              },
            },
          },
        }),
      ],
    });
    renderWithProviders(<RoleBindings />);
    await screen.findByText("both-binding");
    const row = screen.getByText("both-binding").parentElement!;
    expect(within(row).getByText("sel:tier=prod")).toBeInTheDocument();
  });
});

describe("RoleBindings — a scope that names no part, or an empty-value label", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it.each<[string, VarroaRoleBindingScope, string]>([
    ["an empty-value label", { controllerSelector: { matchLabels: { env: "" } } }, "sel:env="],
    [
      "an empty-value label beside a label",
      { controllerSelector: { matchLabels: { env: "", tier: "prod" } } },
      "sel:env=,tier=prod",
    ],
    ["an empty scope", {}, "All controllers"],
    ["an empty namespace list", { namespaces: [] }, "All controllers"],
    ["an empty selector", { controllerSelector: {} }, "All controllers"],
    [
      "a namespace and an empty selector",
      { namespaces: ["ns-a"], controllerSelector: {} },
      "ns:ns-a",
    ],
  ])("prints %s as %s", async (_label, scope, want) => {
    mockListRoleBindings.mockResolvedValue({
      items: [
        createRoleBinding({
          metadata: { name: "probe-binding" },
          spec: {
            subjects: [{ kind: "Group", name: "developers" }],
            roleRef: "varroa:operator",
            scope,
          },
        }),
      ],
    });
    renderWithProviders(<RoleBindings />);
    const row = (await screen.findByText("probe-binding")).parentElement!;
    expect(within(row).getByText(want)).toBeInTheDocument();
    expect(within(row).queryByText("Cluster-wide")).not.toBeInTheDocument();
  });

  it("counts an empty scope under Scoped, not Cluster-wide", async () => {
    const user = userEvent.setup();
    mockListRoleBindings.mockResolvedValue({
      items: [
        createRoleBinding({
          metadata: { name: "open-binding" },
          spec: { subjects: [{ kind: "User", name: "alice" }], roleRef: "varroa:admin" },
        }),
        createRoleBinding({
          metadata: { name: "empty-binding" },
          spec: {
            subjects: [{ kind: "User", name: "bob" }],
            roleRef: "varroa:operator",
            scope: {},
          },
        }),
      ],
    });
    renderWithProviders(<RoleBindings />);
    await waitFor(() => {
      expect(screen.getByText("open-binding")).toBeInTheDocument();
    });

    await user.click(screen.getByRole("button", { name: /^Cluster-wide/ }));
    expect(screen.getByText("open-binding")).toBeInTheDocument();
    expect(screen.queryByText("empty-binding")).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: /^Scoped/ }));
    expect(screen.queryByText("open-binding")).not.toBeInTheDocument();
    expect(screen.getByText("empty-binding")).toBeInTheDocument();
  });
});
