import { describe, it, expect } from "vitest";
import { ApiError } from "../hooks/useApi";
import { parseChecks, refusalChecks, refusalText } from "./preflightRefusal";

const checks = [
  { id: "quota", status: "fail", message: "requested cpu 2 exceeds remaining 1" },
  { id: "ingress-host", status: "warn", message: "host claimed" },
  { id: "name", status: "pass", message: "free" },
  { id: "version", status: "fail", message: "too old" },
];

describe("preflightRefusal", () => {
  it("parseChecks reads every check of an ApiError body", () => {
    const e = new ApiError(400, "The request could not be completed.", { error: "preflight failed", checks });
    expect(parseChecks(e)).toEqual(checks);
  });

  it("parseChecks answers an empty list for a plain Error, a body without checks, and a string", () => {
    expect(parseChecks(new Error("boom"))).toEqual([]);
    expect(parseChecks(new ApiError(400, "x", { error: "nope" }))).toEqual([]);
    expect(parseChecks("preflight failed")).toEqual([]);
  });

  it("parseChecks drops an entry that is not a check", () => {
    const e = new ApiError(400, "x", { checks: [checks[0], { id: "bad" }, null, 3] });
    expect(parseChecks(e)).toEqual([checks[0]]);
  });

  it("refusalChecks lists failed checks, then warning checks, and drops passes", () => {
    const e = new ApiError(400, "x", { checks });
    expect(refusalChecks(e)).toEqual([checks[0], checks[3], checks[1]]);
  });

  it("refusalText names the preflight failure when a check failed", () => {
    const e = new ApiError(400, "The request could not be completed.", { error: "preflight failed", checks });
    expect(refusalText(e)).toBe("Preflight checks failed.");
  });

  it("refusalText answers the server text, then the status copy", () => {
    expect(refusalText(new ApiError(400, "The request could not be completed.", { error: "bundle not found" }))).toBe("bundle not found");
    expect(refusalText(new ApiError(400, "The request could not be completed.", {}))).toBe("The request could not be completed.");
  });

  it("refusalText answers the message of a plain Error", () => {
    expect(refusalText(new Error("network down"))).toBe("network down");
    expect(refusalText("text")).toBe("unknown error");
  });
});
