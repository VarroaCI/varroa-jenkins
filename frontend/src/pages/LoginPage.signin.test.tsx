import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Routes, Route } from "react-router-dom";
import { renderWithProviders } from "../test/render-utils";
import { ProtectedRoute } from "../components/ProtectedRoute";
import { ApiError } from "../hooks/useApi";
import { LoginPage } from "./LoginPage";

// The real AuthProvider, ProtectedRoute, LoginPage, and login() run here.
// Only the BFF reads are mocked. A 401 dispatches the unauthorized event, as
// bffFetch does.
const mockBffFetch = vi.fn();
vi.mock("../hooks/useApi", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../hooks/useApi")>()),
  bffFetch: (...args: unknown[]) => mockBffFetch(...args),
}));

function unauthorized(): Promise<never> {
  window.dispatchEvent(new Event("varroa:unauthorized"));
  return Promise.reject(new ApiError(401, "Your session has expired."));
}

// stubLocation stands in for window.location. replaceState writes the new
// query into the stub, as a browser does.
function stubLocation(pathname: string, search: string) {
  const loc = { href: "", pathname, search, assign: vi.fn(), reload: vi.fn(), replace: vi.fn() };
  vi.stubGlobal("location", loc);
  vi.spyOn(window.history, "replaceState").mockImplementation((_s, _t, url) => {
    const u = new URL(String(url), "https://varroa.example.com");
    loc.pathname = u.pathname;
    loc.search = u.search;
  });
  return loc;
}

describe("sign-in after a failure", () => {
  beforeEach(() => {
    localStorage.clear();
    mockBffFetch.mockReset();
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("the login page shows the provider failure and returns to the first page", async () => {
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "oidc", localAccounts: false });
      if (path === "/me") return unauthorized();
      return Promise.resolve({});
    });
    const search = "?error=access_denied&return=%2Foauth%2Fconsent%3Frequest%3Dabc";
    const loc = stubLocation("/login", search);
    const user = userEvent.setup();
    renderWithProviders(
      <Routes>
        <Route path="login" element={<LoginPage />} />
      </Routes>,
      { route: "/login" + search, authMode: "oidc" },
    );

    expect(await screen.findByRole("alert")).toHaveTextContent(
      "The sign-in did not complete. You canceled it, or the identity provider refused it.",
    );
    expect(loc.search).toBe("?return=%2Foauth%2Fconsent%3Frequest%3Dabc");

    await user.click(screen.getByRole("button", { name: "Sign in with SSO" }));
    await waitFor(() => {
      expect(loc.href).toBe(`/api/v1/auth/login?return=${encodeURIComponent("/oauth/consent?request=abc")}`);
    });
  });

  it("a refused local account beside OIDC keeps the form and shows the refusal", async () => {
    mockBffFetch.mockImplementation((path: string) => {
      if (path === "/auth-config") return Promise.resolve({ mode: "oidc", localAccounts: true });
      if (path === "/me") return unauthorized();
      // The refusal arrives after a render, as a network answer does.
      if (path === "/login") return new Promise((_res, rej) => setTimeout(() => unauthorized().catch(rej), 20));
      return Promise.resolve({});
    });
    const loc = stubLocation("/oauth/consent", "?request=abc");
    const user = userEvent.setup();
    renderWithProviders(
      <Routes>
        <Route element={<ProtectedRoute />}>
          <Route path="oauth/consent" element={<div>consent</div>} />
        </Route>
      </Routes>,
      { route: "/oauth/consent?request=abc", authMode: "oidc" },
    );

    await user.click(await screen.findByRole("button", { name: "Sign in with a local account" }));
    await user.type(screen.getByLabelText("Username"), "rescue");
    await user.type(screen.getByLabelText("Password"), "wrong");
    await user.click(screen.getByRole("button", { name: "Sign in" }));

    expect(await screen.findByRole("alert")).toHaveTextContent("Invalid credentials.");
    expect(screen.getByLabelText("Username")).toBeInTheDocument();
    expect(loc.reload).not.toHaveBeenCalled();
    expect(loc.assign).not.toHaveBeenCalled();
    expect(loc.search).toBe("?request=abc");
  });
});
