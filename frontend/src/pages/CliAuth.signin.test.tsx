import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { renderWithProviders } from "../test/render-utils";
import CliAuth from "./CliAuth";

// The real AuthProvider, LoginPage, and login() run here. Only the BFF reads are mocked.
const mockBffFetch = vi.fn();
vi.mock("../hooks/useApi", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../hooks/useApi")>()),
  bffFetch: (...args: unknown[]) => mockBffFetch(...args),
}));

const CLI_SEARCH = "?port=49152&state=AbC_-09xyz&name=varroactl%40box";
const CLI_PATH = "/cli-auth" + CLI_SEARCH;

// stubLocation stands in for window.location at the CLI login URL.
function stubLocation() {
  const loc = {
    href: "",
    pathname: "/cli-auth",
    search: CLI_SEARCH,
    assign: vi.fn(),
    reload: vi.fn(),
    replace: vi.fn(),
  };
  vi.stubGlobal("location", loc);
  return loc;
}

describe("CliAuth sign-in with no session in oidc mode", () => {
  beforeEach(() => {
    localStorage.clear();
    mockBffFetch.mockReset();
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "oidc", localAccounts: true });
      if (path === "/me") return Promise.resolve(null);
      if (path === "/login") return Promise.resolve({ id_token: "token789", expires_in: 3600 });
      return Promise.resolve({});
    });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("an SSO sign-in sends the CLI path and query as return", async () => {
    const loc = stubLocation();
    const user = userEvent.setup();
    renderWithProviders(<CliAuth />, { route: CLI_PATH, authMode: "oidc" });
    await user.click(await screen.findByRole("button", { name: "Sign in with SSO" }));
    await waitFor(() => {
      expect(loc.href).toBe(`/api/v1/auth/login?return=${encodeURIComponent(CLI_PATH)}`);
    });
    expect(loc.assign).not.toHaveBeenCalled();
    expect(loc.replace).not.toHaveBeenCalled();
  });

  it("a local account sign-in loads the CLI page again", async () => {
    const loc = stubLocation();
    const user = userEvent.setup();
    renderWithProviders(<CliAuth />, { route: CLI_PATH, authMode: "oidc" });
    await user.click(await screen.findByRole("button", { name: "Sign in with a local account" }));
    await user.type(screen.getByLabelText("Username"), "alice");
    await user.type(screen.getByLabelText("Password"), "secret");
    await user.click(screen.getByRole("button", { name: "Sign in" }));
    await waitFor(() => {
      expect(loc.reload).toHaveBeenCalledTimes(1);
    });
    expect(mockBffFetch).toHaveBeenCalledWith("/login", {
      method: "POST",
      body: JSON.stringify({ username: "alice", password: "secret" }),
    });
    expect(loc.assign).not.toHaveBeenCalled();
    expect(loc.href).toBe("");
  });
});
