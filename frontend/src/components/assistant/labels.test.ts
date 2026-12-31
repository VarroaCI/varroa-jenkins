import { describe, it, expect } from "vitest";
import { actorText, labelFor, missingLabels, stateLine, tokenLine, A1_VALUES, STATE_LABELS, SKIP_LABELS, HTTP_LABELS, STREAM_ERROR_LABELS } from "./labels";

describe("assistant labels", () => {
  it("labels every registry value", () => {
    expect(missingLabels()).toEqual([]);
  });

  it("names a person, a hidden build, and a build", () => {
    expect(actorText("alice")).toBe("alice");
    expect(actorText("run:payments")).toBe("run:payments");
    expect(actorText({ tenant: "payments", job: "payments/deploy", runId: "r1", buildNumber: 41 })).toBe("the build payments/deploy #41");
    expect(actorText({ tenant: "payments", job: "payments/deploy", runId: "r1" })).toBe("the build of payments/deploy");
  });

  it("falls back to the raw value for an unknown code", () => {
    expect(labelFor("sessionStates", "running")).toBe(STATE_LABELS.running);
    expect(labelFor("httpCodes", "note_too_long")).toBe(HTTP_LABELS.note_too_long);
    expect(labelFor("errorCodes", "something_new")).toBe("something_new");
  });

  it("labels every stream error code and falls back to the code", () => {
    for (const code of A1_VALUES.streamErrorCodes) {
      expect(labelFor("streamErrorCodes", code)).toBe(STREAM_ERROR_LABELS[code]);
      expect(STREAM_ERROR_LABELS[code]).not.toBe("");
    }
    expect(A1_VALUES.streamErrorCodes).toHaveLength(20);
    expect(labelFor("streamErrorCodes", "something_new")).toBe("something_new");
  });

  it("labels the four codes of a push to an open pull request", () => {
    expect(labelFor("streamErrorCodes", "branch_moved")).toBe("Another person pushed to the branch of the pull request.");
    expect(labelFor("streamErrorCodes", "base_changed")).toBe("The pull request has another target branch now.");
    expect(labelFor("streamErrorCodes", "branch_gone")).toBe("The branch of the pull request is gone.");
    expect(labelFor("streamErrorCodes", "pull_request_closed")).toBe("The pull request is closed or merged.");
  });

  it("builds the footer state line", () => {
    expect(stateLine(null, null)).toBe("No session");
    expect(stateLine("waiting_approval", null)).toBe("State: Waiting for approval");
    expect(stateLine("skipped", "kill_switch")).toBe(`State: ${STATE_LABELS.skipped} · ${SKIP_LABELS.kill_switch}`);
    expect(stateLine("completed", "kill_switch")).toBe("State: Completed");
    expect(stateLine("skipped", null)).toBe("State: Skipped");
  });

  it("builds the footer token line", () => {
    expect(tokenLine(1200, 340, false)).toBe("Tokens: 1200 prompt · 340 completion");
    expect(tokenLine(1200, 340, true)).toBe("Tokens: 1200 prompt · 340 completion (estimated)");
  });
});
