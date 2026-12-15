import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { ApiError } from "../hooks/useApi";
import type { OAuthRequest } from "../types";
import OAuthConsent from "./OAuthConsent";
import { FRAMED_TEXT, isFramed } from "./oauthFrame";

vi.mock("./oauthFrame", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./oauthFrame")>();
  return { ...actual, isFramed: vi.fn(() => false) };
});

const getOAuthRequest = vi.fn();
const approveOAuthRequest = vi.fn();
const denyOAuthRequest = vi.fn();
vi.mock("../api/client", () => ({
  getOAuthRequest: (...a: unknown[]) => getOAuthRequest(...a),
  approveOAuthRequest: (...a: unknown[]) => approveOAuthRequest(...a),
  denyOAuthRequest: (...a: unknown[]) => denyOAuthRequest(...a),
}));

const ID = "abcdefghijklmnopqrstuvwxyz";
const NEXT = `/api/v1/oauth/authorize/${ID}`;

// The texts of the design (D22).
const T = {
  loading: "Loading the sign-in request…",
  sending: "Sending you back to the app…",
  expired: "This sign-in request expired. Start the sign-in again in the app.",
  complete: "This sign-in request is complete. Return to the app.",
  wrongBrowser: "This sign-in request started in another browser. Start the sign-in again in the app, in this browser.",
  wrongAccount: "Another account opened this sign-in request. Start the sign-in again in the app.",
  noUserObject: "Varroa has no user record for your account. Sign out, sign in again, and start the sign-in again in the app.",
  sessionStale: "Your sign-in does not match your account. Sign out, sign in again, and start the sign-in again in the app.",
  grantLimit: "You have 50 connected apps. Revoke one on the API keys page, then try again.",
  failed: "The request failed.",
  loopback: "This app runs on your computer. Allow it only if you started this sign-in in an app on this computer.",
  readAsked: "The app asked for read access only.",
  roles: "Your roles still limit each call. Revoke the access at any time on the API keys page.",
};

function request(over: Partial<OAuthRequest> = {}, client: Partial<OAuthRequest["client"]> = {}): OAuthRequest {
  return {
    id: ID,
    state: "pending",
    expiresAt: "2030-01-01T00:00:00Z",
    nonce: "nonce-1",
    signedInAs: "alice",
    client: {
      id: "https://client.example.com/meta.json",
      name: "Example",
      kind: "metadataDocument",
      verified: true,
      idHost: "client.example.com",
      loopbackOnly: false,
      ...client,
    },
    redirectUri: "https://app.example.com/cb",
    redirectHost: "app.example.com",
    ceiling: "mcp:write",
    ...over,
  };
}

function renderConsent(search = `?request=${ID}`) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter initialEntries={[`/oauth/consent${search}`]}>
        <Routes>
          <Route path="/oauth/consent" element={<OAuthConsent />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

async function pendingPage(req: OAuthRequest = request()) {
  getOAuthRequest.mockResolvedValue(req);
  renderConsent();
  await screen.findByRole("heading", { name: `Allow ${req.client.name} to use Varroa?` });
}

function alertText(): string {
  return screen.getByRole("alert").textContent ?? "";
}

let assign: ReturnType<typeof vi.fn>;

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(isFramed).mockReturnValue(false);
  assign = vi.fn();
  vi.stubGlobal("location", { ...window.location, assign });
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("OAuthConsent part 1: load and show", () => {
  it("shows the loading state", async () => {
    getOAuthRequest.mockReturnValue(new Promise(() => {}));
    renderConsent();
    expect(await screen.findByRole("status")).toHaveTextContent(T.loading);
  });

  it("shows the snapshot fields of a pending request", async () => {
    await pendingPage();
    expect(getOAuthRequest).toHaveBeenCalledWith(ID);
    expect(screen.getByText(/^Signed in as/).textContent).toBe("Signed in as alice.");
    expect(screen.getByText(/^After you allow it/).textContent).toBe(
      "After you allow it, Varroa sends you back to app.example.com.",
    );
    expect(screen.getByText(/^Your roles still limit/).textContent).toBe(T.roles);
    expect(screen.getByRole("link", { name: "API keys page" })).toHaveAttribute("href", "/api-keys");
    expect(screen.getByRole("button", { name: "Allow" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Deny" })).toBeInTheDocument();
    expect(screen.queryByText(T.loopback)).toBeNull();
  });

  it("isolates the client name in a bdi element in the title", async () => {
    const name = "Evil\u202Eexe.txt";
    getOAuthRequest.mockResolvedValue(request({}, { name }));
    renderConsent();
    const title = await screen.findByRole("heading", { level: 1, name: /^Allow/ });
    const bdi = title.querySelector("bdi");
    expect(bdi).not.toBeNull();
    expect(bdi?.textContent).toBe(name);
    expect(title.textContent).toBe(`Allow ${name} to use Varroa?`);
  });

  it.each([
    ["metadataDocument", "Verified domain: client.example.com"],
    ["static", "Configured by your administrator"],
    ["dynamic", "Unverified: the app named itself"],
  ] as const)("shows the badge of a %s client", async (kind, badge) => {
    await pendingPage(request({}, { kind, verified: kind !== "dynamic", idHost: kind === "metadataDocument" ? "client.example.com" : "" }));
    expect(screen.getByText(badge)).toBeInTheDocument();
  });

  it("shows the loopback warning only for a loopback client", async () => {
    await pendingPage(request({ redirectHost: "127.0.0.1:5555" }, { loopbackOnly: true }));
    expect(screen.getByText(T.loopback)).toBeInTheDocument();
  });

  it("offers both choices under a write ceiling and selects Read only", async () => {
    await pendingPage();
    const write = screen.getByRole("radio", { name: /Read and change/ });
    const read = screen.getByRole("radio", { name: /Read only/ });
    expect(read).toBeChecked();
    expect(write).not.toBeChecked();
    expect(screen.getByText("The app can call each Varroa tool that your roles allow.")).toBeInTheDocument();
    expect(screen.getByText("The app can only read. Tools that change something stay hidden.")).toBeInTheDocument();
    expect(screen.queryByText(T.readAsked)).toBeNull();
  });

  it("offers no write choice under a read ceiling", async () => {
    await pendingPage(request({ ceiling: "mcp:read" }));
    expect(screen.getAllByRole("radio")).toHaveLength(1);
    expect(screen.getByRole("radio", { name: /Read only/ })).toBeChecked();
    expect(screen.queryByText("Read and change")).toBeNull();
    expect(screen.getByText(T.readAsked)).toBeInTheDocument();
  });

  it.each([
    ["expired", T.expired],
    ["consuming", T.complete],
    ["used", T.complete],
  ] as const)("shows the %s state", async (state, text) => {
    getOAuthRequest.mockResolvedValue(request({ state }));
    renderConsent();
    await waitFor(() => expect(alertText()).toBe(text));
    expect(screen.queryByRole("button", { name: "Allow" })).toBeNull();
    expect(assign).not.toHaveBeenCalled();
  });

  it.each(["approved", "denied"] as const)("sends a request in the state %s to its callback one time", async (state) => {
    getOAuthRequest.mockResolvedValue(request({ state }));
    renderConsent();
    await waitFor(() => expect(assign).toHaveBeenCalledWith(NEXT));
    expect(screen.getByRole("status")).toHaveTextContent(T.sending);
    expect(screen.queryByRole("button", { name: "Allow" })).toBeNull();
    expect(assign).toHaveBeenCalledTimes(1);
  });

  it.each([
    ["404", new ApiError(404, "x", { error: "not found" }), T.expired],
    ["403 wrong_browser", new ApiError(403, "x", { error: "x", code: "wrong_browser" }), T.wrongBrowser],
    ["403 wrong_account", new ApiError(403, "x", { error: "x", code: "wrong_account" }), T.wrongAccount],
    ["403 with no code", new ApiError(403, "x", { error: "a session is required" }), T.failed],
    ["503", new ApiError(503, "x", { error: "temporarily_unavailable" }), T.failed],
  ])("shows the read error %s", async (_name, err, text) => {
    getOAuthRequest.mockRejectedValue(err);
    renderConsent();
    await waitFor(() => expect(alertText()).toBe(text));
  });

  it("reads the request again after Try again", async () => {
    const user = userEvent.setup();
    getOAuthRequest.mockRejectedValueOnce(new ApiError(503, "x", { error: "temporarily_unavailable" }));
    getOAuthRequest.mockResolvedValueOnce(request());
    renderConsent();
    await user.click(await screen.findByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("heading", { name: "Allow Example to use Varroa?" })).toBeInTheDocument();
    expect(getOAuthRequest).toHaveBeenCalledTimes(2);
  });

  it("shows the expired state with no request parameter", async () => {
    renderConsent("");
    expect(alertText()).toBe(T.expired);
    expect(getOAuthRequest).not.toHaveBeenCalled();
  });
});

describe("OAuthConsent part 2: the decision", () => {
  it("approves with Read only by default", async () => {
    const user = userEvent.setup();
    approveOAuthRequest.mockResolvedValue({ next: NEXT });
    await pendingPage();
    await user.click(screen.getByRole("button", { name: "Allow" }));
    expect(approveOAuthRequest).toHaveBeenCalledWith(ID, "nonce-1", "mcp:read");
    await waitFor(() => expect(assign).toHaveBeenCalledWith(NEXT));
  });

  it("approves with Read and change", async () => {
    const user = userEvent.setup();
    approveOAuthRequest.mockResolvedValue({ next: NEXT });
    await pendingPage();
    await user.click(screen.getByRole("radio", { name: /Read and change/ }));
    await user.click(screen.getByRole("button", { name: "Allow" }));
    expect(approveOAuthRequest).toHaveBeenCalledWith(ID, "nonce-1", "mcp:write");
  });

  it("approves with Read only under a read ceiling", async () => {
    const user = userEvent.setup();
    approveOAuthRequest.mockResolvedValue({ next: NEXT });
    await pendingPage(request({ ceiling: "mcp:read" }));
    await user.click(screen.getByRole("button", { name: "Allow" }));
    expect(approveOAuthRequest).toHaveBeenCalledWith(ID, "nonce-1", "mcp:read");
  });

  it("denies", async () => {
    const user = userEvent.setup();
    denyOAuthRequest.mockResolvedValue({ next: NEXT });
    await pendingPage();
    await user.click(screen.getByRole("button", { name: "Deny" }));
    expect(denyOAuthRequest).toHaveBeenCalledWith(ID, "nonce-1");
    expect(approveOAuthRequest).not.toHaveBeenCalled();
    await waitFor(() => expect(assign).toHaveBeenCalledWith(NEXT));
  });

  it("shows the sending state while the decision runs", async () => {
    const user = userEvent.setup();
    approveOAuthRequest.mockReturnValue(new Promise(() => {}));
    await pendingPage();
    await user.click(screen.getByRole("button", { name: "Allow" }));
    expect(screen.getByRole("status")).toHaveTextContent(T.sending);
    expect(screen.queryByRole("button", { name: "Allow" })).toBeNull();
  });

  it.each(["https://evil.example/api/v1/oauth/authorize/x", "/api/v1/oauth/authorizex", "//evil.example/", ""])(
    "does not follow the next value %j",
    async (next) => {
      const user = userEvent.setup();
      approveOAuthRequest.mockResolvedValue({ next });
      await pendingPage();
      await user.click(screen.getByRole("button", { name: "Allow" }));
      await waitFor(() => expect(alertText()).toBe(T.failed));
      expect(screen.getByRole("button", { name: "Try again" })).toBeInTheDocument();
      expect(assign).not.toHaveBeenCalled();
    },
  );

  it.each([
    ["403 wrong_browser", new ApiError(403, "x", { error: "x", code: "wrong_browser" }), T.wrongBrowser],
    ["403 wrong_account", new ApiError(403, "x", { error: "x", code: "wrong_account" }), T.wrongAccount],
    ["403 session_stale", new ApiError(403, "x", { error: "x", code: "session_stale" }), T.sessionStale],
    ["409 no_user_object", new ApiError(409, "x", { error: "x", code: "no_user_object" }), T.noUserObject],
    ["409 grant_limit", new ApiError(409, "x", { error: "x", code: "grant_limit" }), T.grantLimit],
    ["404", new ApiError(404, "x", { error: "not found" }), T.expired],
    ["403 with no code", new ApiError(403, "x", { error: "origin not allowed" }), T.failed],
    ["400", new ApiError(400, "x", { error: "invalid nonce" }), T.failed],
    ["500", new ApiError(500, "x", { error: "failed to read the account" }), T.failed],
  ])("shows the decision error %s", async (_name, err, text) => {
    const user = userEvent.setup();
    approveOAuthRequest.mockRejectedValue(err);
    await pendingPage();
    await user.click(screen.getByRole("button", { name: "Allow" }));
    await waitFor(() => expect(alertText()).toBe(text));
    expect(assign).not.toHaveBeenCalled();
  });

  it("reads the request again after a plain 409 and shows its state", async () => {
    const user = userEvent.setup();
    approveOAuthRequest.mockRejectedValue(new ApiError(409, "x", { error: "the sign-in request is not pending" }));
    getOAuthRequest.mockResolvedValueOnce(request()).mockResolvedValueOnce(request({ state: "used" }));
    renderConsent();
    await user.click(await screen.findByRole("button", { name: "Allow" }));
    await waitFor(() => expect(alertText()).toBe(T.complete));
    expect(getOAuthRequest).toHaveBeenCalledTimes(2);
    expect(assign).not.toHaveBeenCalled();
  });

  it("goes to the callback when the read after a plain 409 shows a decision", async () => {
    const user = userEvent.setup();
    approveOAuthRequest.mockRejectedValue(new ApiError(409, "x", { error: "the sign-in request is not pending" }));
    getOAuthRequest.mockResolvedValueOnce(request()).mockResolvedValueOnce(request({ state: "denied" }));
    renderConsent();
    await user.click(await screen.findByRole("button", { name: "Allow" }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith(NEXT));
    expect(screen.getByRole("status")).toHaveTextContent(T.sending);
  });

  it("returns to the pending request after Try again", async () => {
    const user = userEvent.setup();
    approveOAuthRequest.mockRejectedValue(new ApiError(503, "x", { error: "temporarily_unavailable" }));
    await pendingPage();
    await user.click(screen.getByRole("button", { name: "Allow" }));
    await user.click(await screen.findByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("button", { name: "Allow" })).toBeInTheDocument();
  });
});

describe("OAuthConsent in a frame", () => {
  it("shows only the refusal text and makes no request", () => {
    vi.mocked(isFramed).mockReturnValue(true);
    renderConsent();
    expect(alertText()).toBe(FRAMED_TEXT);
    expect(screen.queryAllByRole("button")).toHaveLength(0);
    expect(getOAuthRequest).not.toHaveBeenCalled();
  });

  it("shows the request of an unframed page", async () => {
    await pendingPage();
    expect(screen.getByRole("button", { name: "Allow" })).toBeInTheDocument();
  });
});
