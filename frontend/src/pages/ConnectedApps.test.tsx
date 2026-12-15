import { beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { ToastProvider } from "../components/Toast";
import { ApiError } from "../hooks/useApi";
import type { OAuthGrant } from "../types";
import ConnectedApps, { accessLabel } from "./ConnectedApps";

const listMyOAuthGrants = vi.fn();
const revokeMyOAuthGrant = vi.fn();
vi.mock("../api/client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../api/client")>()),
  listMyOAuthGrants: (...a: unknown[]) => listMyOAuthGrants(...a),
  revokeMyOAuthGrant: (...a: unknown[]) => revokeMyOAuthGrant(...a),
}));

let auth: { mcpOAuth?: boolean } | null = { mcpOAuth: true };
vi.mock("../context/AuthContext", () => ({
  useOptionalAuth: () => auth,
}));

function grant(over: Partial<OAuthGrant> = {}): OAuthGrant {
  return {
    id: "0123456789abcdef0123456789abcdef",
    ownerKind: "user",
    clientId: "dcr_abc",
    clientName: "Example",
    clientKind: "dynamic",
    verified: false,
    scope: "mcp:write offline_access",
    createdAt: "2026-12-01T10:00:00Z",
    expiresAt: "2027-03-01T10:00:00Z",
    ...over,
  };
}

function renderApps() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <ConnectedApps />
      </ToastProvider>
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  vi.clearAllMocks();
  auth = { mcpOAuth: true };
});

describe("ConnectedApps", () => {
  it.each([
    ["false", { mcpOAuth: false }],
    ["missing", {}],
    ["outside an auth provider", null],
  ])("is hidden and reads nothing when mcpOAuth is %s", (_name, value) => {
    auth = value;
    renderApps();
    expect(screen.queryByRole("heading", { name: "Connected apps" })).toBeNull();
    expect(screen.queryByRole("table")).toBeNull();
    expect(listMyOAuthGrants).not.toHaveBeenCalled();
  });

  it("shows one row with its fields and no token", async () => {
    listMyOAuthGrants.mockResolvedValue({ items: [grant()] });
    renderApps();
    const row = (await screen.findByText("Example")).closest("tr")!;
    expect(within(row).getByText("Unverified")).toBeInTheDocument();
    expect(within(row).getByText("Read and change")).toBeInTheDocument();
    expect(within(row).getByText("Never")).toBeInTheDocument();
    expect(within(row).getByRole("button", { name: "Revoke" })).toBeInTheDocument();
    expect(row.textContent).not.toMatch(/vma_|vmr_/);
    expect(screen.getByRole("heading", { name: "Connected apps" })).toBeInTheDocument();
  });

  it("isolates each client name in a bdi element in the row and the dialog", async () => {
    const user = userEvent.setup();
    const name = "Evil\u202Eexe.txt";
    listMyOAuthGrants.mockResolvedValue({ items: [grant({ clientName: name })] });
    renderApps();
    const row = (await screen.findByRole("button", { name: "Revoke" })).closest("tr")!;
    const cell = row.querySelector("bdi");
    expect(cell?.textContent).toBe(name);
    await user.click(within(row).getByRole("button", { name: "Revoke" }));
    const heading = within(screen.getByRole("dialog")).getByRole("heading");
    expect(heading.querySelector("bdi")?.textContent).toBe(name);
    expect(heading.textContent).toBe(`Revoke access for ${name}?`);
  });

  it("shows the empty state with the MCP URL", async () => {
    listMyOAuthGrants.mockResolvedValue({ items: [] });
    renderApps();
    const empty = await screen.findByText(/^No app is connected\./);
    expect(empty.textContent).toMatch(/^No app is connected\. An MCP client that you point at http.*\/api\/v1\/mcp asks you to sign in and then shows here\.$/);
  });

  it("shows 50 grants", async () => {
    listMyOAuthGrants.mockResolvedValue({
      items: Array.from({ length: 50 }, (_, i) => grant({ id: i.toString(16).padStart(32, "0"), clientName: `App ${i}` })),
    });
    renderApps();
    await screen.findByText("App 49");
    expect(screen.getAllByRole("button", { name: "Revoke" })).toHaveLength(50);
  });

  it("shows a load error with Retry", async () => {
    const user = userEvent.setup();
    listMyOAuthGrants.mockRejectedValueOnce(new ApiError(503, "x")).mockResolvedValueOnce({ items: [grant()] });
    renderApps();
    await user.click(await screen.findByRole("button", { name: "Retry" }));
    expect(await screen.findByText("Example")).toBeInTheDocument();
  });

  it("revokes after the confirmation and removes the row", async () => {
    const user = userEvent.setup();
    listMyOAuthGrants.mockResolvedValueOnce({ items: [grant()] }).mockResolvedValueOnce({ items: [] });
    revokeMyOAuthGrant.mockResolvedValue(undefined);
    renderApps();
    await user.click(await screen.findByRole("button", { name: "Revoke" }));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByRole("heading").textContent).toBe("Revoke access for Example?");
    expect(within(dialog).getByText("The app loses access within one minute. It must ask you again to connect.")).toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Revoke" }));
    expect(revokeMyOAuthGrant).toHaveBeenCalledWith("0123456789abcdef0123456789abcdef");
    await waitFor(() => expect(screen.queryByText("Example")).toBeNull());
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(await screen.findByText(/^No app is connected\./)).toBeInTheDocument();
  });

  it("keeps the row when the revoke fails, and Cancel closes the dialog", async () => {
    const user = userEvent.setup();
    listMyOAuthGrants.mockResolvedValue({ items: [grant()] });
    revokeMyOAuthGrant.mockRejectedValue(new ApiError(503, "x"));
    renderApps();
    await user.click(await screen.findByRole("button", { name: "Revoke" }));
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Revoke" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("The access was not revoked. Try again.");
    await user.click(screen.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.getByText("Example")).toBeInTheDocument();
  });

  it("names the access of a scope", () => {
    expect(accessLabel("mcp:write offline_access")).toBe("Read and change");
    expect(accessLabel("mcp:read")).toBe("Read only");
    expect(accessLabel("mcp:read offline_access")).toBe("Read only");
  });
});
