import { beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import OAuthError from "./OAuthError";
import { FRAMED_TEXT, isFramed } from "./oauthFrame";

vi.mock("./oauthFrame", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./oauthFrame")>();
  return { ...actual, isFramed: vi.fn(() => false) };
});

// The code table of the design (D22). The page must show these exact texts.
const D22_TEXTS: Record<string, string> = {
  invalid_client: "This app's registration is gone. Remove the Varroa server from the app and add it again.",
  invalid_redirect_uri: "The app asked to return to an address that it did not register. Varroa stopped the sign-in.",
  invalid_request: "The sign-in request from the app is not valid. Start the sign-in again in the app.",
  request_expired: "This sign-in request expired. Start the sign-in again in the app.",
  request_used: "This sign-in request is already complete. Return to the app.",
  wrong_browser: "This sign-in request started in another browser. Start the sign-in again in the app, in this browser.",
  wrong_account: "Another account approved this sign-in request. Start the sign-in again in the app.",
  temporarily_unavailable: "Varroa cannot complete the sign-in now. Try again in a minute.",
  account_removed: "Your account no longer exists. Ask an administrator.",
  grant_limit: "You have 50 connected apps. Revoke one on the API keys page, then try again.",
  server_error: "The sign-in failed. Start the sign-in again in the app.",
};

function renderAt(search: string) {
  return render(
    <MemoryRouter initialEntries={[`/oauth/error${search}`]}>
      <OAuthError />
    </MemoryRouter>,
  );
}

describe("OAuthError", () => {
  it.each(Object.entries(D22_TEXTS))("shows the text of %s", (code, text) => {
    renderAt(`?code=${code}`);
    expect(screen.getByRole("alert").textContent).toBe(text);
    expect(screen.getByText(`code: ${code}`)).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "Sign-in request" })).toBeInTheDocument();
  });

  it.each(["?code=%3Cscript%3E", "?code=unknown", "?code=", "", "?code=constructor", "?code=__proto__", "?error=wrong_browser"])(
    "shows the server_error text for %j and no text of the request",
    (search) => {
      const { container } = renderAt(search);
      expect(screen.getByRole("alert").textContent).toBe(D22_TEXTS.server_error);
      expect(screen.getByText("code: server_error")).toBeInTheDocument();
      expect(container.textContent).not.toContain("<script>");
      expect(container.textContent).not.toContain("unknown");
      expect(container.innerHTML).not.toContain("<script>");
    },
  );

  it("reads only the code parameter", () => {
    renderAt("?code=request_used&error=wrong_browser&error_description=evil");
    expect(screen.getByRole("alert").textContent).toBe(D22_TEXTS.request_used);
    expect(screen.queryByText(/evil/)).toBeNull();
  });

  it("links the API keys page for grant_limit", () => {
    renderAt("?code=grant_limit");
    expect(screen.getByRole("link", { name: "API keys page" })).toHaveAttribute("href", "/api-keys");
  });
});

describe("OAuthError in a frame", () => {
  beforeEach(() => {
    vi.mocked(isFramed).mockReturnValue(false);
  });

  it("shows only the refusal text", () => {
    vi.mocked(isFramed).mockReturnValue(true);
    renderAt("?code=request_used");
    expect(screen.getByRole("alert").textContent).toBe(FRAMED_TEXT);
    expect(screen.queryByText("code: request_used")).toBeNull();
    expect(screen.queryByText(D22_TEXTS.request_used)).toBeNull();
  });
});

