import { describe, it, expect } from "vitest";
import { FEATURES_OFF } from "../../context/FeaturesContext";
import { contextDiffers, contextLabel, routeContext } from "./routeContext";

describe("routeContext", () => {
  it.each([
    ["/pipelines/payments/payments%2Fapi/tests/case1", { route: "test-case", tenant: "payments", job: "payments/api" }],
    ["/pipelines/payments/payments%2Fapi/0192f0e4", { route: "build", tenant: "payments", job: "payments/api", run: "0192f0e4" }],
    ["/pipelines/payments/payments%2Fapi", { route: "job", tenant: "payments", job: "payments/api" }],
    ["/pipelines/payments/tasks", { route: "tenant", tenant: "payments" }],
    ["/pipelines/payments/tasks/nightly", { route: "tenant", tenant: "payments" }],
    ["/pipelines/payments", { route: "tenant", tenant: "payments" }],
    ["/controllers/core/ci/main", { route: "controller", controller: "core/ci/main" }],
    ["/cells", { route: "cells" }],
    ["/locks", { route: "locks" }],
    ["/activity", { route: "activity" }],
    ["/", { route: "dashboard" }],
    ["/settings/users", { route: "settings" }],
  ])("maps %s", (path, want) => {
    expect(routeContext(path, { ...FEATURES_OFF, agentTasks: true })).toEqual(want);
  });

  it("maps a task path to a job and a build with agent tasks off", () => {
    expect(routeContext("/pipelines/payments/tasks", FEATURES_OFF)).toEqual({ route: "job", tenant: "payments", job: "tasks" });
    expect(routeContext("/pipelines/payments/tasks/r1", FEATURES_OFF)).toEqual({ route: "build", tenant: "payments", job: "tasks", run: "r1" });
  });

  it("names a cell when the page hint says so", () => {
    expect(routeContext("/controllers/core/ci/main", FEATURES_OFF, { cell: true })).toEqual({
      route: "controller",
      controller: "core/ci/main",
      cell: "core/ci/main",
    });
  });

  it("returns dashboard for an empty path", () => {
    expect(routeContext("", FEATURES_OFF)).toEqual({ route: "dashboard" });
  });

  it("compares the objects a context names", () => {
    expect(contextDiffers({ tenant: "a" }, { tenant: "a" })).toBe(false);
    expect(contextDiffers({ tenant: "a" }, { tenant: "b" })).toBe(true);
    expect(contextDiffers({ run: "1" }, {})).toBe(true);
  });

  it("labels each route", () => {
    expect(contextLabel({ route: "build", tenant: "p", job: "j", run: "0192f0e4abcdef" })).toBe("Build 0192f0e4 of p/j");
    expect(contextLabel({ route: "job", tenant: "p", job: "j" })).toBe("Job p/j");
    expect(contextLabel({ route: "tenant", tenant: "p" })).toBe("Tenant p");
    expect(contextLabel({ route: "controller", controller: "c/n/x" })).toBe("Controller c/n/x");
    expect(contextLabel({ route: "controller", controller: "c/n/x", cell: "c/n/x" })).toBe("Cell c/n/x");
    expect(contextLabel({ route: "cells" })).toBe("Cells");
    expect(contextLabel({ route: "locks" })).toBe("Locks");
    expect(contextLabel({ route: "activity" })).toBe("Activity");
    expect(contextLabel({ route: "dashboard" })).toBe("Overview");
    expect(contextLabel({ route: "settings" })).toBe("settings");
    expect(contextLabel({})).toBe("");
  });
});
