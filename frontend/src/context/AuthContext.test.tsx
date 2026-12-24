import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { renderWithProviders } from "../test/render-utils";
import { oidcReturnTarget, useAuth } from "./AuthContext";
import { createMeResponse } from "../test/factories";

// ---- Mocks ----

const mockBffFetch = vi.fn();
vi.mock("../hooks/useApi", () => ({
  bffFetch: (...args: unknown[]) => mockBffFetch(...args),
  logout: vi.fn().mockResolvedValue(undefined),
}));

const { mockInitTelemetry } = vi.hoisted(() => ({ mockInitTelemetry: vi.fn() }));
vi.mock("../telemetry", () => ({ initTelemetry: mockInitTelemetry }));

// ---- Test consumer component ----

function AuthTestComponent() {
  const auth = useAuth();
  return (
    <div>
      <span data-testid="loading">{String(auth.isLoading)}</span>
      <span data-testid="authenticated">{String(auth.isAuthenticated)}</span>
      <span data-testid="user-name">{auth.user?.name ?? "null"}</span>
      <span data-testid="auth-mode">{auth.authMode ?? "null"}</span>
      <span data-testid="local-accounts">{String(auth.localAccounts)}</span>
      <span data-testid="mcp-oauth">{String(auth.mcpOAuth)}</span>
      <span data-testid="permissions-loading">{String(auth.permissionsLoading)}</span>
      <span data-testid="permissions-error">{auth.permissionsError?.message ?? "null"}</span>
      <span data-testid="auth-error">{auth.authError ?? "null"}</span>
      <span data-testid="phase">{auth.phase}</span>
      <button data-testid="login-btn" onClick={() => auth.login("testuser", "testpass")}>
        Login
      </button>
      <button data-testid="logout-btn" onClick={() => auth.logout()}>
        Logout
      </button>
    </div>
  );
}

beforeEach(() => {
  localStorage.clear();
  mockBffFetch.mockReset();
});

// ---- Tests ----

describe("AuthContext", () => {
  it("provides isLoading: true initially when /me is pending", async () => {
    // Keep /me unresolved so isLoading stays true.
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "local" });
      if (path === "/me") return new Promise(() => {}); // never settles
      return Promise.resolve({});
    });

    renderWithProviders(<AuthTestComponent />);

    await waitFor(() => {
      expect(screen.getByTestId("loading")).toHaveTextContent("true");
    });
  });

  it("provides user data once /me resolves", async () => {
    const user = createMeResponse({ name: "Test User", email: "test@example.com" });
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "local" });
      if (path === "/me") return Promise.resolve(user);
      return Promise.resolve({});
    });

    renderWithProviders(<AuthTestComponent />);

    await waitFor(() => {
      expect(screen.getByTestId("loading")).toHaveTextContent("false");
    });
    expect(screen.getByTestId("user-name")).toHaveTextContent("Test User");
    expect(screen.getByTestId("authenticated")).toHaveTextContent("true");
  });

  it("sets isAuthenticated to false when user is null", async () => {
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "local" });
      if (path === "/me") return Promise.resolve(null);
      return Promise.resolve({});
    });

    renderWithProviders(<AuthTestComponent />);

    await waitFor(() => {
      expect(screen.getByTestId("loading")).toHaveTextContent("false");
    });
    expect(screen.getByTestId("authenticated")).toHaveTextContent("false");
    expect(screen.getByTestId("user-name")).toHaveTextContent("null");
  });

  it.each([
    ["starts the tracing for a signed-in user", true, true, 1],
    ["starts no tracing for a signed-out user", false, true, 0],
    ["starts no tracing while the chart turns it off", true, false, 0],
  ])("%s", async (_name, signedIn, tracesEnabled, calls) => {
    window.__VARROA_TELEMETRY__ = { tracesEnabled, samplerRatio: 1 };
    mockInitTelemetry.mockClear();
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "local" });
      if (path === "/me") return Promise.resolve(signedIn ? createMeResponse() : null);
      return Promise.resolve({});
    });

    renderWithProviders(<AuthTestComponent />);

    await waitFor(() => {
      expect(screen.getByTestId("loading")).toHaveTextContent("false");
    });
    // The import of the library settles after the render.
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(mockInitTelemetry).toHaveBeenCalledTimes(calls);
    delete window.__VARROA_TELEMETRY__;
  });

  it("reports permissionsLoading while a signed-in user's permissions are pending", async () => {
    let resolvePerms: (v: unknown) => void = () => {};
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "local" });
      if (path === "/me") return Promise.resolve(createMeResponse());
      if (path === "/me/permissions") return new Promise((r) => { resolvePerms = r; });
      return Promise.resolve({});
    });

    renderWithProviders(<AuthTestComponent />);

    await waitFor(() => {
      expect(screen.getByTestId("authenticated")).toHaveTextContent("true");
    });
    expect(screen.getByTestId("permissions-loading")).toHaveTextContent("true");

    resolvePerms({ global: {} });
    await waitFor(() => {
      expect(screen.getByTestId("permissions-loading")).toHaveTextContent("false");
    });
  });

  it("reports permissionsError and stops loading when the permissions read fails", async () => {
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "local" });
      if (path === "/me") return Promise.resolve(createMeResponse());
      if (path === "/me/permissions") return Promise.reject(new Error("bad gateway"));
      return Promise.resolve({});
    });

    renderWithProviders(<AuthTestComponent />);

    await waitFor(() => {
      expect(screen.getByTestId("permissions-error")).toHaveTextContent("bad gateway");
    });
    expect(screen.getByTestId("permissions-loading")).toHaveTextContent("false");
  });

  it("does not report permissionsLoading for a signed-out user", async () => {
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "local" });
      if (path === "/me") return Promise.resolve(null);
      return Promise.resolve({});
    });

    renderWithProviders(<AuthTestComponent />);

    await waitFor(() => {
      expect(screen.getByTestId("loading")).toHaveTextContent("false");
    });
    expect(screen.getByTestId("permissions-loading")).toHaveTextContent("false");
  });

  it("reads authMode from /auth-config", async () => {
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "oidc" });
      if (path === "/me") return Promise.resolve(createMeResponse());
      return Promise.resolve({});
    });

    renderWithProviders(<AuthTestComponent />);

    await waitFor(() => {
      expect(screen.getByTestId("auth-mode")).toHaveTextContent("oidc");
    });
  });

  it("login() with local auth calls bffFetch and stores token/user in localStorage", async () => {
    const user = userEvent.setup();

    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "local" });
      if (path === "/me") return Promise.resolve(createMeResponse({ name: "Test User" }));
      if (path === "/login") return Promise.resolve({ id_token: "token123", expires_in: 3600 });
      return Promise.resolve({});
    });

    renderWithProviders(<AuthTestComponent />);

    // Wait for auth config to be available (login checks authConfig?.mode).
    await waitFor(() => {
      expect(screen.getByTestId("auth-mode")).toHaveTextContent("local");
    });

    await user.click(screen.getByTestId("login-btn"));

    // Login calls bffFetch with POST and credentials.
    await waitFor(() => {
      expect(mockBffFetch).toHaveBeenCalledWith(
        "/login",
        expect.objectContaining({
          method: "POST",
          body: JSON.stringify({ username: "testuser", password: "testpass" }),
        }),
      );
    });

    expect(localStorage.getItem("varroa_id_token")).toBe("token123");
    expect(localStorage.getItem("varroa_user")).toBe("testuser");
  });

  it("login() with credentials posts to /login when local accounts run beside OIDC", async () => {
    const user = userEvent.setup();
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "oidc", localAccounts: true });
      if (path === "/me") return Promise.resolve(createMeResponse());
      if (path === "/login") return Promise.resolve({ id_token: "token456", expires_in: 3600 });
      return Promise.resolve({});
    });

    renderWithProviders(<AuthTestComponent />);
    await waitFor(() => {
      expect(screen.getByTestId("local-accounts")).toHaveTextContent("true");
    });
    expect(screen.getByTestId("auth-mode")).toHaveTextContent("oidc");

    await user.click(screen.getByTestId("login-btn"));
    await waitFor(() => {
      expect(mockBffFetch).toHaveBeenCalledWith(
        "/login",
        expect.objectContaining({ method: "POST" }),
      );
    });
    expect(localStorage.getItem("varroa_id_token")).toBe("token456");
  });

  it("mcpOAuth is false when auth-config holds no mcpOAuth field", async () => {
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "oidc", localAccounts: false, cookieDomain: "" });
      if (path === "/me") return Promise.resolve(createMeResponse());
      return Promise.resolve({});
    });

    renderWithProviders(<AuthTestComponent />);
    await waitFor(() => {
      expect(screen.getByTestId("auth-mode")).toHaveTextContent("oidc");
    });
    expect(screen.getByTestId("mcp-oauth")).toHaveTextContent("false");
  });

  it("mcpOAuth is true when auth-config holds mcpOAuth true", async () => {
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "oidc", localAccounts: false, cookieDomain: "", mcpOAuth: true });
      if (path === "/me") return Promise.resolve(createMeResponse());
      return Promise.resolve({});
    });

    renderWithProviders(<AuthTestComponent />);
    await waitFor(() => {
      expect(screen.getByTestId("mcp-oauth")).toHaveTextContent("true");
    });
  });

  it("logout() clears localStorage and sets me query data to null", async () => {
    const user = userEvent.setup();

    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "local" });
      if (path === "/me") return Promise.resolve(createMeResponse({ name: "Test User" }));
      if (path === "/logout") return Promise.resolve(undefined);
      return Promise.resolve({});
    });

    // Pre-populate localStorage as if already logged in.
    localStorage.setItem("varroa_id_token", "old-token");
    localStorage.setItem("varroa_user", "testuser");

    const { queryClient } = renderWithProviders(<AuthTestComponent />);

    // Wait for auth to be ready (isAuthenticated).
    await waitFor(() => {
      expect(screen.getByTestId("authenticated")).toHaveTextContent("true");
    });

    await user.click(screen.getByTestId("logout-btn"));

    // localStorage should be cleared.
    await waitFor(() => {
      expect(localStorage.getItem("varroa_id_token")).toBeNull();
      expect(localStorage.getItem("varroa_user")).toBeNull();
    });

    // "me" query data should be null.
    expect(queryClient.getQueryData(["me"])).toBeNull();
  });
});

describe("login return", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  // stubLocation stands in for window.location at pathname and search.
  function stubLocation(pathname: string, search = "") {
    const loc = { href: "", pathname, search, assign: vi.fn(), reload: vi.fn() };
    vi.stubGlobal("location", loc);
    return loc;
  }

  async function loginWith(config: Record<string, unknown>) {
    const user = userEvent.setup();
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve(config);
      if (path === "/me") return Promise.reject(new Error("401"));
      if (path === "/login") return Promise.resolve({ id_token: "token789", expires_in: 3600 });
      return Promise.resolve({});
    });
    renderWithProviders(<AuthTestComponent />);
    await waitFor(() => {
      expect(screen.getByTestId("auth-mode")).toHaveTextContent(String(config.mode));
    });
    await user.click(screen.getByTestId("login-btn"));
  }

  it.each([
    ["/oauth/consent", "?request=abc", "/oauth/consent?request=abc"],
    ["/controllers", "", "/controllers"],
    ["/cli-auth", "?port=49152&state=AbC_-09xyz&name=varroactl%40box", "/cli-auth?port=49152&state=AbC_-09xyz&name=varroactl%40box"],
    ["//evil.example", "", "/"],
    ["/\\evil.example", "", "/"],
    ["/login", "?state=%2Fcli-auth", "/"],
    ["/login/", "", "/"],
    ["/login", "?return=%2Foauth%2Fconsent%3Frequest%3Dabc", "/oauth/consent?request=abc"],
    ["/login", "?error=access_denied&return=%2Fcontrollers", "/controllers"],
    ["/login", "?return=%2Fcli-auth%3Fport%3D49152%26state%3DAbC_-09xyz%26name%3Dvarroactl%2540box", "/cli-auth?port=49152&state=AbC_-09xyz&name=varroactl%40box"],
    ["/login", "?return=%2F%2Fevil.example", "/"],
    ["/login", "?return=%2F%5Cevil.example", "/"],
    ["/login", "?return=https%3A%2F%2Fevil.example%2F", "/"],
    ["/login", "?return=%2Flogin%3Freturn%3D%252Fcontrollers", "/"],
    ["/login/", "?return=%2Flogin%2F", "/"],
    ["/login", "?return=", "/"],
  ])("an OIDC login on %s%s sends return=%s", async (pathname, search, want) => {
    const loc = stubLocation(pathname, search);
    await loginWith({ mode: "oidc", localAccounts: false });
    await waitFor(() => {
      expect(loc.href).toBe(`/api/v1/auth/login?return=${encodeURIComponent(want)}`);
    });
    expect(oidcReturnTarget({ pathname, search })).toBe(want);
  });

  it.each([
    ["local", { mode: "local" }],
    ["ldap", { mode: "ldap" }],
    ["a local account beside OIDC", { mode: "oidc", localAccounts: true }],
  ])("a %s login loads the page again", async (_name, config) => {
    const loc = stubLocation("/oauth/consent", "?request=abc");
    await loginWith(config);
    await waitFor(() => {
      expect(loc.reload).toHaveBeenCalledTimes(1);
    });
    expect(loc.assign).not.toHaveBeenCalled();
    expect(loc.href).toBe("");
  });

  it("a local login on /login goes to the root", async () => {
    const loc = stubLocation("/login", "?next=//evil.example");
    await loginWith({ mode: "local" });
    await waitFor(() => {
      expect(loc.assign).toHaveBeenCalledWith("/");
    });
    expect(loc.reload).not.toHaveBeenCalled();
  });

  it("a local account login on /login goes to the root and not to the return value", async () => {
    const loc = stubLocation("/login", "?return=%2Foauth%2Fconsent%3Frequest%3Dabc");
    await loginWith({ mode: "oidc", localAccounts: true });
    await waitFor(() => {
      expect(loc.assign).toHaveBeenCalledWith("/");
    });
    expect(loc.reload).not.toHaveBeenCalled();
    expect(loc.href).toBe("");
  });
});

describe("provider callback error", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it.each([
    ["/login", "?error=access_denied&return=%2Foauth%2Fconsent%3Frequest%3Dabc", "/login?return=%2Foauth%2Fconsent%3Frequest%3Dabc"],
    ["/oauth/consent", "?request=abc&error=access_denied", "/oauth/consent?request=abc"],
    ["/login", "?error=access_denied", "/login"],
  ])("on %s%s keeps the other parameters", async (pathname, search, want) => {
    vi.stubGlobal("location", { href: "", pathname, search, assign: vi.fn(), reload: vi.fn() });
    const replace = vi.spyOn(window.history, "replaceState").mockImplementation(() => {});
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "oidc", localAccounts: false });
      if (path === "/me") return Promise.reject(new Error("401"));
      return Promise.resolve({});
    });
    renderWithProviders(<AuthTestComponent />);
    await waitFor(() => {
      expect(screen.getByTestId("auth-error")).toHaveTextContent("access_denied");
    });
    expect(screen.getByTestId("phase")).toHaveTextContent("error");
    expect(replace).toHaveBeenCalledWith({}, "", want);
  });
});
