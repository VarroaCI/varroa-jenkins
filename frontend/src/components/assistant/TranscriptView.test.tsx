import { describe, it, expect, vi, afterEach } from "vitest";
import { act, render, screen } from "@testing-library/react";
import { TranscriptView } from "./TranscriptView";
import { emptyModel, type TranscriptModel } from "./transcript";
import { REDUCED_MOTION_QUERY } from "../../hooks/useReducedMotion";

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

function callModel(result: TranscriptModel["calls"][string]["result"]): TranscriptModel {
  return {
    ...emptyModel(),
    rows: [{ kind: "call", callId: "c1" }],
    calls: {
      c1: {
        callId: "c1",
        name: "restart_run",
        arguments: { run: "r1" },
        class: "write",
        createdAt: "2026-10-22T10:00:00Z",
        result,
      },
    },
  };
}

function errorModel(code: string, message: string): TranscriptModel {
  return { ...emptyModel(), rows: [{ kind: "error", seq: 1, code, message }] };
}

describe("TranscriptView", () => {
  it("shows the label of an error code, not the raw code", () => {
    render(<TranscriptView model={errorModel("budget_session", "")} />);
    const row = screen.getByRole("alert");
    expect(row.textContent).toBe("The session token budget is spent.");
    expect(row.textContent).not.toContain("budget_session");
    expect(row.getAttribute("title")).toBe("budget_session: ");
  });

  it("keeps the message out of the row and puts it in the title with the code", () => {
    render(<TranscriptView model={errorModel("provider_error", "provider call failed")} />);
    const row = screen.getByRole("alert");
    expect(row.textContent).toBe("The model provider answered with an error.");
    expect(row.getAttribute("title")).toBe("provider_error: provider call failed");
  });

  it("shows an unknown code as the code", () => {
    render(<TranscriptView model={errorModel("future_code", "")} />);
    expect(screen.getByRole("alert").textContent).toBe("future_code");
  });

  it("renders a notice and no result block for a withheld result", () => {
    const { container } = render(
      <TranscriptView
        model={callModel({
          content: "",
          isError: false,
          dataLevel: "logs",
          createdAt: "2026-10-22T10:00:01Z",
          withheld: true,
        })}
      />,
    );
    expect(screen.getByText("Tool result withheld. You do not have permission to view it.")).toBeTruthy();
    expect(container.querySelectorAll("pre")).toHaveLength(1);
    expect(container.querySelector("pre")?.textContent).toContain("\"run\": \"r1\"");
  });

  it("renders the content of an ordinary result", () => {
    const { container } = render(
      <TranscriptView
        model={callModel({
          content: "ok:restart_run",
          isError: false,
          dataLevel: "logs",
          createdAt: "2026-10-22T10:00:01Z",
          withheld: false,
        })}
      />,
    );
    expect(screen.queryByText(/withheld/)).toBeNull();
    expect(container.querySelectorAll("pre")).toHaveLength(2);
    expect(screen.getByText("ok:restart_run")).toBeTruthy();
  });

  it("names the open tool call in the status line", () => {
    const m = { ...callModel(undefined), state: "running" as const };
    render(<TranscriptView model={m} />);
    expect(screen.getByRole("status").textContent).toContain("restart_run · In progress");
  });

  it("shows nothing in the status line while text streams", () => {
    const m: TranscriptModel = {
      ...emptyModel(),
      rows: [{ kind: "turn", turn: 1 }],
      turns: { 1: { text: "Hello", final: false } },
    };
    render(<TranscriptView model={m} />);
    expect(screen.getByRole("status").textContent).toBe("");
  });

  it("renders a pending message after the rows", () => {
    render(<TranscriptView model={emptyModel()} pending={{ text: "queued", afterSeq: 0, sending: true }} />);
    expect(screen.getByText("queued")).toBeTruthy();
    expect(screen.getByRole("status").textContent).toContain("Sending…");
  });

  it("opens a call row while its approval is pending", () => {
    const m = callModel(undefined);
    m.calls.c1.approval = {
      id: "a1", sessionId: "s1", callId: "c1", tool: "restart_run", arguments: {},
      targetKind: "run", targetRef: "r1", state: "pending", expiresAt: "2026-10-22T10:05:00Z",
    };
    const { container } = render(<TranscriptView model={m} approvalActions={() => <button type="button">Approve</button>} />);
    expect(container.querySelector("details")?.hasAttribute("open")).toBe(true);
    expect(screen.getByRole("button", { name: "Approve" })).toBeTruthy();
  });

  it("skips an empty final turn", () => {
    const m: TranscriptModel = {
      ...emptyModel(),
      rows: [{ kind: "turn", turn: 1 }],
      turns: { 1: { text: "", final: true } },
    };
    render(<TranscriptView model={m} />);
    expect(screen.queryByText("…")).toBeNull();
    expect(screen.getByRole("status").textContent).toBe("");
  });

  it("renders replayed text at once", () => {
    const m: TranscriptModel = {
      ...emptyModel(),
      live: false,
      rows: [{ kind: "turn", turn: 1 }],
      turns: { 1: { text: "Replayed text", final: false } },
    };
    render(<TranscriptView model={m} />);
    expect(screen.getByText("Replayed text")).toBeTruthy();
  });

  it("reveals live text over one window", () => {
    vi.useFakeTimers({ toFake: ["requestAnimationFrame", "cancelAnimationFrame"] });
    const m: TranscriptModel = {
      ...emptyModel(),
      live: true,
      rows: [{ kind: "turn", turn: 1 }],
      turns: { 1: { text: "alpha beta gamma", final: true } },
    };
    render(<TranscriptView model={m} />);
    expect(screen.queryByText("alpha beta gamma")).toBeNull();
    act(() => vi.advanceTimersByTime(600));
    expect(screen.getByText("alpha beta gamma")).toBeTruthy();
  });

  it("renders live text at once under reduced motion", () => {
    vi.stubGlobal("matchMedia", (query: string) => ({
      matches: query === REDUCED_MOTION_QUERY,
      media: query,
      addEventListener: () => undefined,
      removeEventListener: () => undefined,
    }));
    const m: TranscriptModel = {
      ...emptyModel(),
      live: true,
      rows: [{ kind: "turn", turn: 1 }],
      turns: { 1: { text: "calm text", final: true } },
    };
    render(<TranscriptView model={m} />);
    expect(screen.getByText("calm text")).toBeTruthy();
  });
});

describe("TranscriptView of an agent task run", () => {
  const MARKUP = "<img src=x onerror=alert(1)> [link](https://evil.example) ![x](https://evil.example/p.png) # Title";

  it("shows output, a result, and an error message as inert text", () => {
    const model: TranscriptModel = {
      ...emptyModel(),
      rows: [
        { kind: "output", seq: 1, stream: "stdout", parts: [MARKUP] },
        { kind: "output", seq: 2, stream: "stderr", parts: [`stderr ${MARKUP}`] },
        { kind: "result", seq: 3, result: { summary: MARKUP } },
        { kind: "result", seq: 4, result: `text ${MARKUP}` },
        { kind: "status", seq: 5, phase: MARKUP, message: "" },
        { kind: "status", seq: 7, phase: "fork_no_pull_request", message: MARKUP },
        { kind: "error", seq: 6, code: "start_failed", message: MARKUP },
      ],
    };
    const { container } = render(<TranscriptView model={model} taskRun />);
    expect(container.querySelector("img, a, h1, h2, script")).toBeNull();
    expect(container.textContent?.split(MARKUP)).toHaveLength(8);
    expect(screen.getByRole("alert").textContent).toBe(`The sandbox did not start.${MARKUP}`);
  });

  it("shows the start, the stream name, and the bundle size", () => {
    const model: TranscriptModel = {
      ...emptyModel(),
      rows: [
        { kind: "status", seq: 1, phase: "started", message: "" },
        { kind: "output", seq: 2, stream: "stdout", parts: ["one\n", "two"] },
        { kind: "output", seq: 3, stream: "stderr", parts: ["bad"] },
        { kind: "bundle", seq: 4, size: 2048 },
      ],
    };
    const { container } = render(<TranscriptView model={model} taskRun />);
    expect(screen.getByText("The sandbox started.")).toBeInTheDocument();
    expect(container.querySelectorAll("pre")[0].textContent).toBe("one\ntwo");
    expect(screen.getAllByText("Standard error")).toHaveLength(1);
    expect(screen.getByText(/Varroa received the commits of the run/).textContent).toContain("(2048 bytes)");
  });

  it("shows the cause of a missing key in a conversation, and no message of another code", () => {
    const message = "Varroa cannot read the key of the provider lab. The secrets engine is locked.";
    const model: TranscriptModel = {
      ...emptyModel(),
      rows: [
        { kind: "error", seq: 1, code: "session_key_missing", message },
        { kind: "error", seq: 2, code: "provider_error", message: "hidden cause" },
      ],
    };
    render(<TranscriptView model={model} />);
    expect(screen.getByText(message)).toBeInTheDocument();
    expect(screen.queryByText("hidden cause")).toBeNull();
  });

  it("shows the message of a run for a fork as one status line", () => {
    const model: TranscriptModel = {
      ...emptyModel(),
      rows: [{ kind: "status", seq: 1, phase: "fork_no_pull_request", message: "a run for a fork opens no pull request" }],
    };
    render(<TranscriptView model={model} taskRun />);
    expect(screen.getByText("Status: a run for a fork opens no pull request")).toBeInTheDocument();
    expect(screen.queryByText(/fork_no_pull_request/)).toBeNull();
  });

  it("names the state of the run, and never says that it thinks", () => {
    const { rerender } = render(<TranscriptView model={emptyModel()} sessionState="running" taskRun />);
    expect(screen.getByRole("status").textContent).toBe("Running…");
    const waiting: TranscriptModel = { ...emptyModel(), rows: [{ kind: "status", seq: 1, phase: "waiting", message: "no worker is free, so the run waits" }] };
    rerender(<TranscriptView model={waiting} sessionState="running" taskRun />);
    expect(screen.getByRole("status").textContent).toBe("Waiting for a free worker");
    rerender(<TranscriptView model={{ ...waiting, rows: [...waiting.rows, { kind: "status", seq: 2, phase: "started", message: "" }] }} sessionState="running" taskRun />);
    expect(screen.getByRole("status").textContent).toBe("Running…");
    rerender(<TranscriptView model={emptyModel()} sessionState="waiting_approval" taskRun />);
    expect(screen.getByRole("status").textContent).toBe("Waiting for approval");
    rerender(<TranscriptView model={{ ...emptyModel(), state: "completed" }} sessionState="running" taskRun />);
    expect(screen.getByRole("status").textContent).toBe("");
  });
});
