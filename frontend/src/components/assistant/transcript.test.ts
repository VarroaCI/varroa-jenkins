import { describe, it, expect } from "vitest";
import { applyEvent, callDurationMs, callLabel, cutUtf8, emptyModel, OUTPUT_PART_CHARS, type CallView } from "./transcript";
import type { AssistantFrame } from "../../types/assistant";

const at = "2026-10-18T10:00:00Z";
const frame = (seq: number, type: AssistantFrame["type"], data: Record<string, unknown> = {}): AssistantFrame => ({
  seq,
  type,
  data: { created_at: at, ...data },
});

describe("applyEvent", () => {
  it("folds a whole turn into rows and joins the chunks", () => {
    let m = emptyModel();
    m = applyEvent(m, frame(1, "user", { text: "hi" }));
    m = applyEvent(m, frame(2, "assistant", { turn: 1, text: "Hel" }));
    m = applyEvent(m, frame(3, "assistant", { turn: 1, text: "lo", final: true }));
    expect(m.rows).toEqual([
      { kind: "user", seq: 1, text: "hi" },
      { kind: "turn", turn: 1 },
    ]);
    expect(m.turns[1]).toEqual({ text: "Hello", final: true });
    expect(m.lastSeq).toBe(3);
  });

  it("ignores a replayed seq", () => {
    const m = applyEvent(emptyModel(), frame(4, "user", { text: "once" }));
    expect(applyEvent(m, frame(4, "user", { text: "again" }))).toBe(m);
    expect(applyEvent(m, frame(2, "user", { text: "older" }))).toBe(m);
  });

  it("pairs a tool result with its call, then an approval with the call", () => {
    let m = emptyModel();
    m = applyEvent(m, frame(1, "tool_call", { call_id: "c1", name: "restart_run", arguments: { run: "r1" }, class: "write" }));
    m = applyEvent(m, frame(2, "approval_requested", { approval_id: "a1", call_id: "c1", tool: "restart_run", target_kind: "run", target_ref: "r1", expires_at: "2099-01-01T00:00:00Z" }));
    expect(m.calls.c1.approval?.state).toBe("pending");
    expect(callLabel(m.calls.c1)).toBe("Awaiting approval");
    m = applyEvent(m, frame(3, "approval_resolved", { approval_id: "a1", state: "approved", resolved_by: "alice" }));
    expect(m.calls.c1.approval?.state).toBe("approved");
    expect(m.calls.c1.approval?.resolvedBy).toBe("alice");
    const build = applyEvent(m, frame(4, "approval_resolved", { approval_id: "a1", state: "denied", resolved_by: { tenant: "payments", job: "payments/deploy", runId: "r1", buildNumber: 41 } }));
    expect(build.calls.c1.approval?.resolvedBy).toBe("the build payments/deploy #41");
    m = applyEvent(m, frame(4, "tool_result", { call_id: "c1", name: "restart_run", content: "ok", is_error: false, data_level: "logs" }));
    expect(callLabel(m.calls.c1)).toBe("Returned");
    expect(m.calls.c1.result?.dataLevel).toBe("logs");
  });

  it("marks a withheld tool result", () => {
    let m = emptyModel();
    m = applyEvent(m, frame(1, "tool_call", { call_id: "c1", name: "restart_run", arguments: { run: "r1" } }));
    m = applyEvent(m, frame(2, "tool_result", { call_id: "c1", name: "restart_run", content: "", withheld: true }));
    expect(m.calls.c1.result?.withheld).toBe(true);
    expect(m.calls.c1.result?.content).toBe("");
    m = applyEvent(m, frame(3, "tool_call", { call_id: "c2", name: "restart_run", arguments: {} }));
    m = applyEvent(m, frame(4, "tool_result", { call_id: "c2", name: "restart_run", content: "ok", is_error: false }));
    expect(m.calls.c2.result?.withheld).toBe(false);
  });

  it("drops a result for an unknown call and an approval for an unknown id", () => {
    let m = emptyModel();
    m = applyEvent(m, frame(1, "tool_result", { call_id: "ghost", content: "x" }));
    m = applyEvent(m, frame(2, "approval_resolved", { approval_id: "nope", state: "denied" }));
    expect(m.calls).toEqual({});
    expect(m.lastSeq).toBe(2);
  });

  it("keeps errors and records the done frame", () => {
    let m = emptyModel();
    m = applyEvent(m, frame(1, "error", { code: "provider_failed", message: "down" }));
    m = applyEvent(m, frame(2, "done", { state: "failed", stop: "error", usage_estimated: true }));
    expect(m.rows[0]).toEqual({ kind: "error", seq: 1, code: "provider_failed", message: "down" });
    expect(m.state).toBe("failed");
    expect(m.stop).toBe("error");
    expect(m.usageEstimated).toBe(true);
  });

  it("answers the matching label for each approval state", () => {
    const base: CallView = { callId: "c", name: "n", arguments: {}, class: "write", createdAt: at };
    const approval = (state: "pending" | "denied" | "expired" | "approved") => ({
      id: "a", sessionId: "s", tool: "n", arguments: {}, targetKind: "run", targetRef: "r", state, expiresAt: at,
    });
    expect(callLabel({ ...base, approval: approval("denied") })).toBe("Denied");
    expect(callLabel({ ...base, approval: approval("expired") })).toBe("Expired");
    expect(callLabel({ ...base, result: { content: "x", isError: true, dataLevel: "logs", createdAt: at, withheld: false } })).toBe("Error");
    expect(callLabel(base)).toBe("In progress");
  });
});

describe("follow-up turns", () => {
  it("clears the state of the last turn when a follow-up starts", () => {
    let m = applyEvent(emptyModel(), frame(1, "done", { state: "completed" }));
    expect(m.state).toBe("completed");
    m = applyEvent(m, frame(2, "user", { text: "and the fix?" }));
    expect(m.state).toBeNull();
  });
});

describe("live and parked state", () => {
  it("starts not live and keeps live across frames", () => {
    let m = emptyModel();
    expect(m.live).toBe(false);
    m = { ...m, live: true };
    m = applyEvent(m, frame(1, "user", { text: "x" }));
    expect(m.live).toBe(true);
  });

  it("clears the parked state when the last pending approval resolves", () => {
    let m = applyEvent(emptyModel(), frame(1, "user", { text: "fix it" }));
    m = applyEvent(m, frame(2, "tool_call", { call_id: "c1", name: "restart_run", arguments: {}, class: "write" }));
    m = applyEvent(m, frame(3, "approval_requested", { approval_id: "a1", call_id: "c1", tool: "restart_run", target_kind: "run", target_ref: "r1" }));
    m = applyEvent(m, frame(4, "tool_call", { call_id: "c2", name: "restart_run", arguments: {}, class: "write" }));
    m = applyEvent(m, frame(5, "approval_requested", { approval_id: "a2", call_id: "c2", tool: "restart_run", target_kind: "run", target_ref: "r2" }));
    m = applyEvent(m, frame(6, "done", { state: "waiting_approval" }));
    m = applyEvent(m, frame(7, "approval_resolved", { approval_id: "a1", state: "approved" }));
    expect(m.state).toBe("waiting_approval");
    m = applyEvent(m, frame(8, "approval_resolved", { approval_id: "a2", state: "approved" }));
    expect(m.state).toBeNull();
  });
});

describe("callDurationMs", () => {
  it("measures call to result and is null without a result", () => {
    const base: CallView = { callId: "c", name: "n", arguments: {}, class: "read", createdAt: "2026-10-18T10:00:00Z" };
    expect(callDurationMs(base)).toBeNull();
    const done = { ...base, result: { content: "", isError: false, dataLevel: "logs", createdAt: "2026-10-18T10:00:02Z", withheld: false } };
    expect(callDurationMs(done)).toBe(2000);
    const bad = { ...base, result: { ...done.result, createdAt: "nope" } };
    expect(callDurationMs(bad)).toBeNull();
  });
});

describe("cutUtf8", () => {
  it("keeps a short string and never splits a multi-byte character", () => {
    expect(cutUtf8("abc", 10)).toBe("abc");
    const cut = cutUtf8("é".repeat(10), 5);
    expect(new TextEncoder().encode(cut).length).toBeLessThanOrEqual(5);
    expect(cut).toBe("éé");
  });
});

describe("the events of an agent task run", () => {
  const fold = (...frames: AssistantFrame[]) => frames.reduce(applyEvent, emptyModel());

  it("joins consecutive chunks of one stream and starts a block at another stream or event", () => {
    const m = fold(
      frame(1, "task_status", { phase: "started" }),
      frame(2, "output", { chunk: 1, stream: "stdout", text: "a" }),
      frame(3, "output", { chunk: 2, stream: "stdout", text: "b\n" }),
      frame(4, "output", { chunk: 3, stream: "stderr", text: "warn\n" }),
      frame(5, "output", { chunk: 4, stream: "stdout", text: "c" }),
      frame(6, "error", { code: "exit_nonzero", message: "exit code 2" }),
      frame(7, "output", { chunk: 5, stream: "stdout", text: "d" }),
    );
    expect(m.rows).toEqual([
      { kind: "status", seq: 1, phase: "started", message: "" },
      { kind: "output", seq: 2, stream: "stdout", parts: ["ab\n"] },
      { kind: "output", seq: 4, stream: "stderr", parts: ["warn\n"] },
      { kind: "output", seq: 5, stream: "stdout", parts: ["c"] },
      { kind: "error", seq: 6, code: "exit_nonzero", message: "exit code 2" },
      { kind: "output", seq: 7, stream: "stdout", parts: ["d"] },
    ]);
  });

  it("keeps the message of a status", () => {
    const m = fold(frame(1, "task_status", { phase: "fork_no_pull_request", message: "a run for a fork opens no pull request" }));
    expect(m.rows).toEqual([
      { kind: "status", seq: 1, phase: "fork_no_pull_request", message: "a run for a fork opens no pull request" },
    ]);
  });

  it("closes a large part only at a line end, and never changes a published model", () => {
    const big = "x".repeat(OUTPUT_PART_CHARS);
    const first = fold(frame(1, "output", { chunk: 1, stream: "stdout", text: big }));
    const second = applyEvent(first, frame(2, "output", { chunk: 2, stream: "stdout", text: "y\n" }));
    const third = applyEvent(second, frame(3, "output", { chunk: 3, stream: "stdout", text: "z" }));
    expect(first.rows).toEqual([{ kind: "output", seq: 1, stream: "stdout", parts: [big] }]);
    expect(third.rows).toEqual([{ kind: "output", seq: 1, stream: "stdout", parts: [`${big}y\n`, "z"] }]);
  });

  it("tells the result file from the git bundle", () => {
    const m = fold(frame(1, "result", { result: null }), frame(2, "result", { bundle_size: 2048, bundle_sha256: "ab" }));
    expect(m.rows).toEqual([
      { kind: "result", seq: 1, result: null },
      { kind: "bundle", seq: 2, size: 2048 },
    ]);
  });
});
