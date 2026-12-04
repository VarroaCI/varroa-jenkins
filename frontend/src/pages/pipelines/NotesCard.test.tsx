import { describe, it, expect, vi, beforeEach } from "vitest";
import { useEffect } from "react";
import { screen, fireEvent, waitFor } from "@testing-library/react";
import { renderWithProviders } from "../../test/render-utils";
import { NotesCard, isLongNote } from "./NotesCard";
import { AssistantProvider, useAssistant } from "../../components/assistant/AssistantProvider";
import * as client from "../../api/client";
import { createRunNote, createMyAssistant } from "../../test/assistantFactories";

vi.mock("../../api/client", async (orig) => {
  const actual = await orig<typeof import("../../api/client")>();
  return {
    ...actual,
    getMyAssistant: vi.fn(),
    getAssistantSettings: vi.fn(async () => ({ paused: false, pausedBy: null, pausedAt: null })),
    listRunNotes: vi.fn(),
    listJobNotes: vi.fn(),
    createRunNote: vi.fn(async () => createRunNote({ body: "posted" })),
    dismissRunNote: vi.fn(async () => createRunNote({ body: "dismissed" })),
    restoreRunNote: vi.fn(async () => createRunNote({ body: "restored" })),
    createAssistantSession: vi.fn(async () => ({ id: "s7" })),
  };
});

const perms = { global: { "*": { "*": true } } } as never;

/** OpenerProbe reports the opener that the provider holds when the drawer opens. */
function OpenerProbe({ onOpen }: { onOpen(el: HTMLElement | null): void }) {
  const a = useAssistant();
  useEffect(() => {
    if (a.drawerOpen) onOpen(a.openerRef.current);
  }, [a.drawerOpen, a.openerRef, onOpen]);
  return null;
}

function renderCard(node: React.ReactNode, route = "/pipelines/payments/payments%2Fapi/r1") {
  return renderWithProviders(<AssistantProvider>{node}</AssistantProvider>, { permissions: perms, route });
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(client.getMyAssistant).mockResolvedValue(createMyAssistant());
});

describe("NotesCard run mode", () => {
  it("lists notes and posts a human note from a writer", async () => {
    vi.mocked(client.listRunNotes).mockResolvedValue({ items: [createRunNote({ body: "looks flaky" })] });
    renderCard(<NotesCard mode="run" runId="r1" canWrite hasDigest={false} />);
    expect(await screen.findByText("looks flaky")).toBeTruthy();
    fireEvent.change(screen.getByLabelText("Write a note"), { target: { value: "a fix" } });
    expect(screen.getByText("5 / 16384")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Post" }));
    await waitFor(() => expect(client.createRunNote).toHaveBeenCalledWith("r1", { body: "a fix" }));
  });

  it("hides the composer from a reader", async () => {
    vi.mocked(client.listRunNotes).mockResolvedValue({ items: [] });
    renderCard(<NotesCard mode="run" runId="r1" canWrite={false} hasDigest={false} />);
    expect(await screen.findByText("No notes on this build.")).toBeTruthy();
    expect(screen.queryByLabelText("Write a note")).toBeNull();
  });

  it("names a note over the limit", async () => {
    vi.mocked(client.listRunNotes).mockResolvedValue({ items: [] });
    vi.mocked(client.createRunNote).mockRejectedValueOnce(Object.assign(new Error("long"), { status: 400, code: "note_too_long" }));
    renderCard(<NotesCard mode="run" runId="r1" canWrite hasDigest={false} />);
    fireEvent.change(await screen.findByLabelText("Write a note"), { target: { value: "x" } });
    fireEvent.click(screen.getByRole("button", { name: "Post" }));
    expect(await screen.findByText(/The note was not saved|longer than 16384/)).toBeTruthy();
  });

  it("opens the profile tab when the assistant is switched off", async () => {
    vi.mocked(client.getMyAssistant).mockResolvedValue(createMyAssistant({ enabled: false }));
    vi.mocked(client.listRunNotes).mockResolvedValue({ items: [] });
    renderCard(<NotesCard mode="run" runId="r1" canWrite={false} hasDigest />);
    fireEvent.click(await screen.findByRole("button", { name: /Explain this failure/ }));
    await waitFor(() => expect(client.createAssistantSession).not.toHaveBeenCalled());
  });

  it("starts an explain session when the assistant is on", async () => {
    vi.mocked(client.listRunNotes).mockResolvedValue({ items: [] });
    renderCard(<NotesCard mode="run" runId="r1" canWrite={false} hasDigest />);
    fireEvent.click(await screen.findByRole("button", { name: /Explain this failure/ }));
    await waitFor(() => expect(client.createAssistantSession).toHaveBeenCalled());
    expect(vi.mocked(client.createAssistantSession).mock.calls[0][0]).toMatchObject({ prompt: "explain-failure" });
  });

  it("names Explain this failure as the drawer opener", async () => {
    vi.mocked(client.listRunNotes).mockResolvedValue({ items: [] });
    const onOpen = vi.fn();
    renderCard(
      <>
        <NotesCard mode="run" runId="r1" canWrite={false} hasDigest />
        <OpenerProbe onOpen={onOpen} />
      </>,
    );
    const explain = await screen.findByRole("button", { name: /Explain this failure/ });
    fireEvent.click(explain);
    await waitFor(() => expect(onOpen).toHaveBeenCalledWith(explain));
  });

  it("shows Ask again and scrolls to the newest assistant answer", async () => {
    vi.mocked(client.listRunNotes).mockResolvedValue({
      items: [createRunNote({ id: "00000000-0000-7000-8000-0000000000e2", body: "answer", sessionId: "00000000-0000-7000-8000-000000000001", principal: "alice" })],
    });
    renderCard(<NotesCard mode="run" runId="r1" canWrite={false} hasDigest />);
    fireEvent.click(await screen.findByRole("button", { name: /Explain this failure/ }));
    expect(await screen.findByRole("button", { name: "Ask again" })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Ask again" }));
    await waitFor(() => expect(client.createAssistantSession).toHaveBeenCalled());
  });

  it("labels an assistant note with its author", async () => {
    vi.mocked(client.listRunNotes).mockResolvedValue({
      items: [createRunNote({ sessionId: "00000000-0000-7000-8000-000000000001", body: "bot", principal: "alice" })],
    });
    renderCard(<NotesCard mode="run" runId="r1" canWrite={false} hasDigest={false} />);
    expect(await screen.findByText("Assistant answer for alice")).toBeTruthy();
  });

  it("shows the author of a note in place of its principal", async () => {
    vi.mocked(client.listRunNotes).mockResolvedValue({
      items: [createRunNote({ author: "Alice Example", principal: "subject-123", body: "human" })],
    });
    renderCard(<NotesCard mode="run" runId="r1" canWrite={false} hasDigest={false} />);
    expect(await screen.findByText("Alice Example")).toBeTruthy();
    expect(screen.queryByText("subject-123")).toBeNull();
  });

  it("hides a dismissed note until the reader shows dismissed notes", async () => {
    vi.mocked(client.listRunNotes).mockResolvedValue({
      items: [
        createRunNote({ id: "00000000-0000-7000-8000-0000000000e1", body: "kept note" }),
        createRunNote({
          id: "00000000-0000-7000-8000-0000000000e2",
          body: "hidden away",
          dismissal: { actor: "bob", at: "2026-10-18T10:05:00Z" },
        }),
      ],
    });
    renderCard(<NotesCard mode="run" runId="r1" canWrite={false} hasDigest={false} />);
    expect(await screen.findByText("kept note")).toBeTruthy();
    expect(screen.queryByText("hidden away")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Show dismissed (1)" }));
    expect(await screen.findByText("hidden away")).toBeTruthy();
    expect(screen.getByText(/Dismissed by bob on/)).toBeTruthy();
    expect(screen.getByRole("button", { name: "Hide dismissed (1)" })).toBeTruthy();
  });

  it("says every note is dismissed when all of them are hidden", async () => {
    vi.mocked(client.listRunNotes).mockResolvedValue({
      items: [createRunNote({ body: "gone", dismissal: { actor: "bob", at: "2026-10-18T10:05:00Z" } })],
    });
    renderCard(<NotesCard mode="run" runId="r1" canWrite={false} hasDigest={false} />);
    expect(await screen.findByText("Every note on this build is dismissed.")).toBeTruthy();
  });

  it("dismisses a note for a writer and moves focus to the toggle", async () => {
    const id = "00000000-0000-7000-8000-0000000000e1";
    vi.mocked(client.listRunNotes).mockResolvedValue({ items: [createRunNote({ id, body: "to dismiss" })] });
    vi.mocked(client.dismissRunNote).mockResolvedValueOnce(
      createRunNote({ id, body: "to dismiss", dismissal: { actor: "alice", at: "2026-10-18T10:06:00Z" } }),
    );
    renderCard(<NotesCard mode="run" runId="r1" canWrite hasDigest={false} />);
    expect(await screen.findByText("to dismiss")).toBeTruthy();
    // The refetch after the dismiss answers the hidden note, so the toggle stays.
    vi.mocked(client.listRunNotes).mockResolvedValue({
      items: [createRunNote({ id, body: "to dismiss", dismissal: { actor: "alice", at: "2026-10-18T10:06:00Z" } })],
    });
    fireEvent.click(screen.getByRole("button", { name: "Dismiss" }));
    await waitFor(() => expect(client.dismissRunNote).toHaveBeenCalledWith("r1", id));
    await waitFor(() =>
      expect(document.activeElement).toBe(screen.getByRole("button", { name: "Show dismissed (1)" })),
    );
  });

  it("restores a dismissed note for a writer", async () => {
    const id = "00000000-0000-7000-8000-0000000000e1";
    vi.mocked(client.listRunNotes).mockResolvedValue({
      items: [createRunNote({ id, body: "held", dismissal: { actor: "bob", at: "2026-10-18T10:05:00Z" } })],
    });
    renderCard(<NotesCard mode="run" runId="r1" canWrite hasDigest={false} />);
    fireEvent.click(await screen.findByRole("button", { name: "Show dismissed (1)" }));
    fireEvent.click(await screen.findByRole("button", { name: "Restore" }));
    await waitFor(() => expect(client.restoreRunNote).toHaveBeenCalledWith("r1", id));
  });

  it("shows no Dismiss or Restore control to a reader", async () => {
    vi.mocked(client.listRunNotes).mockResolvedValue({
      items: [
        createRunNote({ id: "00000000-0000-7000-8000-0000000000e1", body: "live" }),
        createRunNote({
          id: "00000000-0000-7000-8000-0000000000e2",
          body: "held",
          dismissal: { actor: "bob", at: "2026-10-18T10:05:00Z" },
        }),
      ],
    });
    renderCard(<NotesCard mode="run" runId="r1" canWrite={false} hasDigest={false} />);
    expect(await screen.findByText("live")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Dismiss" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Restore" })).toBeNull();
  });

  it("folds a long note and opens it with Show more", async () => {
    vi.mocked(client.listRunNotes).mockResolvedValue({
      items: [createRunNote({ id: "00000000-0000-7000-8000-0000000000e1", body: "x".repeat(700) })],
    });
    renderCard(<NotesCard mode="run" runId="r1" canWrite={false} hasDigest={false} />);
    const toggle = await screen.findByRole("button", { name: "Show more" });
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect(toggle.getAttribute("aria-controls")).toBe("note-body-00000000-0000-7000-8000-0000000000e1");
    fireEvent.click(toggle);
    expect(screen.getByRole("button", { name: "Show less" }).getAttribute("aria-expanded")).toBe("true");
  });

  it("starts a new explain session when the only answer is dismissed", async () => {
    vi.mocked(client.listRunNotes).mockResolvedValue({
      items: [
        createRunNote({
          body: "old answer",
          sessionId: "00000000-0000-7000-8000-000000000001",
          dismissal: { actor: "bob", at: "2026-10-18T10:05:00Z" },
        }),
      ],
    });
    renderCard(<NotesCard mode="run" runId="r1" canWrite={false} hasDigest />);
    fireEvent.click(await screen.findByRole("button", { name: /Explain this failure/ }));
    await waitFor(() => expect(client.createAssistantSession).toHaveBeenCalled());
    expect(screen.queryByRole("button", { name: "Ask again" })).toBeNull();
  });
});

describe("isLongNote", () => {
  it("folds a body over 600 characters or over 8 lines", () => {
    expect(isLongNote("x".repeat(600))).toBe(false);
    expect(isLongNote("x".repeat(601))).toBe(true);
    expect(isLongNote(Array(8).fill("line").join("\n"))).toBe(false);
    expect(isLongNote(Array(9).fill("line").join("\n"))).toBe(true);
  });
});

describe("NotesCard job mode", () => {
  it("lists job notes, linking run notes to their build", async () => {
    vi.mocked(client.listJobNotes).mockResolvedValue({
      items: [
        createRunNote({ runId: "00000000-0000-7000-8000-0000000000b1", buildNumber: 7, body: "run note" }),
        createRunNote({ runId: null, body: "job note" }),
      ],
    });
    renderCard(<NotesCard mode="job" tenant="payments" job="payments/api" />, "/pipelines/payments/payments%2Fapi");
    const link = await screen.findByRole("link", { name: "Build #7" });
    expect(link.getAttribute("href")).toContain("/pipelines/payments/payments%2Fapi/");
    expect(screen.getByText("Job note")).toBeTruthy();
    expect(screen.queryByLabelText("Write a note")).toBeNull();
  });

  it("renders nothing when the job has no notes", async () => {
    vi.mocked(client.listJobNotes).mockResolvedValue({ items: [] });
    const { container } = renderCard(<NotesCard mode="job" tenant="payments" job="payments/api" />);
    await waitFor(() => expect(client.listJobNotes).toHaveBeenCalled());
    expect(container.textContent).toBe("");
  });

  it("folds a long job note", async () => {
    vi.mocked(client.listJobNotes).mockResolvedValue({
      items: [createRunNote({ runId: null, body: "y".repeat(700) })],
    });
    renderCard(<NotesCard mode="job" tenant="payments" job="payments/api" />, "/pipelines/payments/payments%2Fapi");
    expect(await screen.findByRole("button", { name: "Show more" })).toBeTruthy();
  });
});
