import { describe, expect, it } from "vitest";
import { rerunRefusalText } from "./rerunRefusal";

describe("rerunRefusalText", () => {
  it("answers nothing for a run that Varroa can repeat", () => {
    expect(rerunRefusalText(undefined)).toBeUndefined();
    expect(rerunRefusalText("")).toBeUndefined();
  });

  it("names the route that takes the value", () => {
    expect(rerunRefusalText("masked-parameter")).toMatch(/varroactl run and the --param flag/);
  });

  it("names a reason that it does not know", () => {
    expect(rerunRefusalText("new-reason")).toBe("Varroa cannot repeat this build: new-reason.");
  });
});
