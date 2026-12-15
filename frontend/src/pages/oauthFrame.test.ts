import { afterEach, describe, expect, it, vi } from "vitest";
import { isFramed } from "./oauthFrame";

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("isFramed", () => {
  it("is false in an unframed page", () => {
    expect(isFramed()).toBe(false);
  });

  it("is true when the top window is another window", () => {
    vi.stubGlobal("top", {});
    expect(isFramed()).toBe(true);
  });
});
