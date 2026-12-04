import { describe, it, expect } from "vitest";
import { splitBootMessage } from "./bootFailure";

describe("splitBootMessage", () => {
  it("splits the cause from the container state", () => {
    expect(splitBootMessage("Failed ConfigurationAsCode.init: io.example.Boom: broke\njenkins container exited with code 5 (3 restarts): Error")).toEqual({
      cause: "Failed ConfigurationAsCode.init: io.example.Boom: broke",
      state: "jenkins container exited with code 5 (3 restarts): Error",
    });
  });

  it("trims both parts", () => {
    expect(splitBootMessage("  cause  \n  state  ")).toEqual({ cause: "cause", state: "state" });
  });

  it("gives the whole message as the state when there is no line break", () => {
    expect(splitBootMessage("jenkins container exited with code 5 (3 restarts): Error")).toEqual({
      state: "jenkins container exited with code 5 (3 restarts): Error",
    });
  });

  it("gives an empty state for a missing message", () => {
    expect(splitBootMessage(undefined)).toEqual({ state: "" });
  });
});
