import { describe, it, expect } from "vitest";
import { ApiError } from "../hooks/useApi";
import { deleteRefusalText, isMissingOnDelete } from "./deleteRefusal";

describe("isMissingOnDelete", () => {
  it("is true for a 404 ApiError", () => {
    expect(isMissingOnDelete(new ApiError(404, "This page does not exist.", { error: "group not found" }))).toBe(true);
  });

  it("is false for another status and for a plain object", () => {
    expect(isMissingOnDelete(new ApiError(500, "x"))).toBe(false);
    expect(isMissingOnDelete({ status: 404 })).toBe(false);
  });
});

describe("deleteRefusalText", () => {
  it("names the missing object for a 404", () => {
    const e = new ApiError(404, "This page does not exist.", { error: "group not found" });
    expect(deleteRefusalText(e, "Group", "devs")).toBe('Group "devs" does not exist. Another user or process deleted it.');
  });

  it("keeps the message of a refusal that is not a 404", () => {
    expect(deleteRefusalText(new ApiError(409, "The request conflicts with the current state."), "Group", "devs")).toBe(
      "The request conflicts with the current state.",
    );
  });

  it("keeps the message of a plain Error", () => {
    expect(deleteRefusalText(new Error("boom"), "Group", "devs")).toBe("boom");
  });

  it("returns the generic text for a value that is not an Error", () => {
    expect(deleteRefusalText("nope", "Group", "devs")).toBe("Failed to delete");
  });
});
