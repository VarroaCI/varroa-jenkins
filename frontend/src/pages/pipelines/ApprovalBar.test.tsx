import { act, fireEvent, screen, within } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { createFollowUpApproval, createRunTask, createTaskApproval } from "../../test/agentTaskFactories";
import { renderWithProviders } from "../../test/render-utils";
import type { AssistantApproval } from "../../types/assistant";
import type { Permissions } from "../../types/auth";
import { ApprovalBar } from "./ApprovalBar";

const mockPaused = vi.fn();
vi.mock("../../components/assistant/AssistantProvider", async (orig) => ({
  ...(await orig<typeof import("../../components/assistant/AssistantProvider")>()),
  useAssistant: () => ({ paused: mockPaused() }),
}));
const perms = vi.fn();
vi.mock("../../hooks/usePermissions", async (orig) => ({
  ...(await orig<typeof import("../../hooks/usePermissions")>()),
  usePermissions: () => ({ data: perms() }),
}));

const writer = (...tenants: string[]) =>
  ({ global: {}, scopes: [], tenants: tenants.map((tenant) => ({ tenant, jobs: [], capabilities: { pipelines: { write: true } } })) }) as unknown as Permissions;
const item = (approval: AssistantApproval = createTaskApproval(), taskTenant = "tenant-a") => ({ entry: createRunTask({ state: "waiting_approval", taskTenant }), approval });

function show(items = [item()], onDecide = vi.fn().mockResolvedValue(null)) {
  renderWithProviders(<ApprovalBar approvals={items} buildWaits onShow={vi.fn()} onDecide={onDecide} />);
  return onDecide;
}
const button = (name: string) => screen.getByRole("button", { name });

beforeEach(() => {
  mockPaused.mockReturnValue(false);
  perms.mockReturnValue(writer("tenant-a"));
});

describe("approval bar", () => {
  it("shows nothing with no approval", () => {
    show([]);
    expect(screen.queryByRole("region")).toBeNull();
  });

  it("a pause blocks the approve and not the deny", () => {
    mockPaused.mockReturnValue(true);
    show();
    expect(button("Approve")).toBeDisabled();
    expect(button("Deny")).toBeEnabled();
    expect(screen.getByText("The assistant is paused.")).toBeInTheDocument();
  });

  it("an expired approval blocks both", () => {
    show([item(createTaskApproval({ expiresAt: "2020-01-01T00:00:00Z" }))]);
    expect(button("Approve")).toBeDisabled();
    expect(button("Deny")).toBeDisabled();
    expect(screen.getByText("This approval has expired.")).toBeInTheDocument();
  });

  it("disables both answers at the nearest expiry", () => {
    vi.useFakeTimers({ now: Date.parse("2026-01-01T00:00:00Z") });
    try {
      show([
        item(createTaskApproval({ id: "a", expiresAt: "2026-01-01T00:01:00Z" })),
        item(createTaskApproval({ id: "b", expiresAt: "2026-01-01T00:02:00Z" })),
      ]);
      const enabled = () => screen.getAllByRole("button").map((b) => !(b as HTMLButtonElement).disabled);
      act(() => void vi.advanceTimersByTime(59_999));
      expect(enabled()).toEqual([true, true, true, true]);
      act(() => void vi.advanceTimersByTime(1));
      expect(enabled()).toEqual([false, false, true, true]);
      act(() => void vi.advanceTimersByTime(60_000));
      expect(enabled()).toEqual([false, false, false, false]);
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      vi.useRealTimers();
    }
  });

  it("gives buttons only to the rows of a tenant that the person can write", () => {
    perms.mockReturnValue(writer("tenant-b"));
    show([item(createTaskApproval({ id: "a" }), "tenant-a"), item(createTaskApproval({ id: "b" }), "tenant-b")]);
    const [a, b] = screen.getAllByRole("listitem");
    expect(within(a).queryByRole("button")).toBeNull();
    expect(within(b).getAllByRole("button")).toHaveLength(2);
    expect(screen.getByText("A person with write permission on the tenant tenant-a can answer.")).toBeInTheDocument();
  });

  it("blocks a second answer while the push runs", async () => {
    let end: (text: string | null) => void = () => {};
    const decide = show(undefined, vi.fn(() => new Promise<string | null>((r) => { end = r; })));
    fireEvent.click(button("Approve"));
    expect(button("Approve")).toBeDisabled();
    expect(button("Deny")).toBeDisabled();
    fireEvent.click(button("Approve"));
    fireEvent.click(button("Deny"));
    expect(screen.getByRole("status")).toHaveTextContent("Varroa pushes the branch and opens the pull request…");
    await act(async () => end("The decision was refused."));
    expect(screen.getByRole("alert")).toHaveTextContent("The decision was refused.");
    expect(button("Deny")).toBeEnabled();
    expect(decide).toHaveBeenCalledTimes(1);
  });

  it("renders the title and the branch as inert text, and links no address of another scheme", () => {
    const markup = "<img src=x onerror=alert(1)>";
    show([
      item(createTaskApproval({ id: "a", arguments: { title: markup, branch: markup } })),
      item(createFollowUpApproval({ id: "b", arguments: { commits: [{}], pullRequestNumber: 7, pullRequestUrl: "javascript:alert(1)" } })),
    ]);
    expect(screen.getAllByText(markup)).toHaveLength(2);
    expect(document.querySelector("img")).toBeNull();
    expect(screen.getByText("1 commit to pull request #7")).toBeInTheDocument();
    expect(screen.getAllByRole("link").every((a) => a.getAttribute("href") === "#stage-2")).toBe(true);
  });
});
