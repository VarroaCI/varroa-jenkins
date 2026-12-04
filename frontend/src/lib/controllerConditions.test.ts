import { describe, it, expect } from "vitest";
import { conditionTone, needsLook, jenkinsBootFailed } from "./controllerConditions";

// The live condition lists of the boot-failed and healthy controllers.
const bootFailedList = [
  { type: "Ready", status: "False" },
  { type: "MiteConnected", status: "True" },
  { type: "JenkinsBootFailed", status: "True" },
  { type: "Provisioning", status: "True" },
  { type: "BundleResolved", status: "True" },
];
const testbotList = [
  { type: "Ready", status: "True" },
  { type: "MiteConnected", status: "True" },
  { type: "Provisioning", status: "True" },
  { type: "JenkinsBootFailed", status: "False" },
];

describe("conditionTone", () => {
  it("gives a positive type True as ok, False as bad, and Unknown as warn", () => {
    expect(conditionTone({ type: "Ready", status: "True" })).toBe("ok");
    expect(conditionTone({ type: "Ready", status: "False" })).toBe("bad");
    expect(conditionTone({ type: "Ready", status: "Unknown" })).toBe("warn");
    expect(conditionTone({ type: "MiteConnected", status: "False" })).toBe("bad");
    expect(conditionTone({ type: "CellReady", status: "True" })).toBe("ok");
  });

  it("gives a neutral type neutral for every status", () => {
    for (const status of ["True", "False", "Unknown"]) {
      expect(conditionTone({ type: "Provisioning", status })).toBe("neutral");
      expect(conditionTone({ type: "WarmPool", status })).toBe("neutral");
    }
  });

  it("gives an other type bad when True for a listed type", () => {
    expect(conditionTone({ type: "JenkinsBootFailed", status: "True" })).toBe("bad");
    expect(conditionTone({ type: "Degraded", status: "True" })).toBe("bad");
  });

  it("gives an other type warn when True for an unlisted type", () => {
    expect(conditionTone({ type: "HibernationCronTriggersSkipped", status: "True" })).toBe("warn");
  });

  it("gives an other type ok when False and warn when Unknown", () => {
    expect(conditionTone({ type: "JenkinsBootFailed", status: "False" })).toBe("ok");
    expect(conditionTone({ type: "JenkinsBootFailed", status: "Unknown" })).toBe("warn");
  });
});

describe("sleeping phases", () => {
  for (const phase of ["Hibernated", "Stopped"]) {
    it(`gives a False positive condition neutral tone in ${phase}`, () => {
      expect(conditionTone({ type: "Ready", status: "False" }, phase)).toBe("neutral");
      expect(conditionTone({ type: "MiteConnected", status: "False" }, phase)).toBe("neutral");
    });

    it(`leaves a False positive condition out of the problem list in ${phase}`, () => {
      expect(needsLook({ type: "Ready", status: "False" }, phase)).toBe(false);
      expect(needsLook({ type: "MiteConnected", status: "False" }, phase)).toBe(false);
    });
  }

  it("keeps a False positive condition bad in a running phase", () => {
    expect(conditionTone({ type: "Ready", status: "False" }, "Running")).toBe("bad");
    expect(needsLook({ type: "Ready", status: "False" }, "Running")).toBe(true);
  });
});

describe("needsLook", () => {
  it("lists bad and warn conditions only", () => {
    expect(needsLook({ type: "JenkinsBootFailed", status: "True" })).toBe(true);
    expect(needsLook({ type: "Ready", status: "True" })).toBe(false);
    expect(needsLook({ type: "Provisioning", status: "True" })).toBe(false);
  });

  it("does not list the healthy testbot conditions", () => {
    expect(testbotList.filter((c) => needsLook(c))).toEqual([]);
  });

  it("lists the false Ready and the True JenkinsBootFailed of the live boot-failed list", () => {
    expect(bootFailedList.filter((c) => needsLook(c)).map((c) => c.type)).toEqual(["Ready", "JenkinsBootFailed"]);
  });
});

describe("jenkinsBootFailed", () => {
  it("is true only for a True JenkinsBootFailed condition", () => {
    expect(jenkinsBootFailed({ conditions: bootFailedList })).toBe(true);
    expect(jenkinsBootFailed({ conditions: testbotList })).toBe(false);
    expect(jenkinsBootFailed({})).toBe(false);
  });
});
