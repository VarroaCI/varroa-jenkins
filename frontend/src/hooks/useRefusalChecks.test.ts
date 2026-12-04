import { describe, it, expect } from "vitest";
import { renderHook, act } from "@testing-library/react";
import { ApiError } from "./useApi";
import { useRefusalChecks } from "./useRefusalChecks";

const refused = new ApiError(400, "The request could not be completed.", {
  checks: [{ id: "quota", status: "fail", message: "requested cpu 2 exceeds remaining 1" }],
});

describe("useRefusalChecks", () => {
  it("records the checks of a refusal for the current scope", () => {
    const { result } = renderHook(() => useRefusalChecks("core/ns/a"));
    act(() => { result.current.record(refused); });
    expect(result.current.checks).toEqual([{ id: "quota", status: "fail", message: "requested cpu 2 exceeds remaining 1" }]);
  });

  it("hides the checks when the scope changes", () => {
    const { result, rerender } = renderHook(({ scope }) => useRefusalChecks(scope), {
      initialProps: { scope: "core/ns/a" },
    });
    act(() => { result.current.record(refused); });
    rerender({ scope: "core/ns/b" });
    expect(result.current.checks).toEqual([]);
  });

  it("hides checks recorded for another scope", () => {
    const { result } = renderHook(() => useRefusalChecks("core/ns/a"));
    act(() => { result.current.record(refused, "core/ns/other"); });
    expect(result.current.checks).toEqual([]);
  });

  it("record answers false for a refusal without checks", () => {
    const { result } = renderHook(() => useRefusalChecks("core/ns/a"));
    let recorded = true;
    act(() => { recorded = result.current.record(new Error("boom")); });
    expect(recorded).toBe(false);
    expect(result.current.checks).toEqual([]);
  });

  it("clear drops the checks", () => {
    const { result } = renderHook(() => useRefusalChecks("core/ns/a"));
    act(() => { result.current.record(refused); });
    act(() => { result.current.clear(); });
    expect(result.current.checks).toEqual([]);
  });
});
