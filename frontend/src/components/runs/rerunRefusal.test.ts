import { describe, expect, it } from "vitest";
import { rerunRefusalText } from "./rerunRefusal";

describe("rerunRefusalText", () => {
  it("answers nothing for a run that Varroa can repeat", () => {
    expect(rerunRefusalText(undefined)).toBeUndefined();
    expect(rerunRefusalText("")).toBeUndefined();
  });

  it("names the route that takes the value", () => {
    expect(rerunRefusalText("masked-parameter")).toMatch(/use the Run button of the job, or varroactl run with the --param flag/);
  });

  it("asks for the full value of a cut parameter", () => {
    expect(rerunRefusalText("cut-parameter")).toMatch(/only the start of a long parameter value.*give the full value/);
  });

  it("names a reason that it does not know", () => {
    expect(rerunRefusalText("new-reason")).toBe("Varroa cannot repeat this build: new-reason.");
  });
});
