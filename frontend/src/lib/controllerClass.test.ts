import { describe, it, expect } from "vitest";
import type { ControllerClass } from "../types";
import { classOptionLabel, classSettings } from "./controllerClass";

function cls(name: string, spec: ControllerClass["spec"]): ControllerClass {
  return { apiVersion: "varroa.dev/v1alpha1", kind: "ControllerClass", metadata: { name }, spec };
}

describe("classOptionLabel", () => {
  it("names cpu, memory, and disk in the option label", () => {
    const c = cls("prod-large", {
      resources: { requests: { cpu: "1", memory: "2Gi" } },
      persistence: { size: "100Gi" },
    });
    expect(classOptionLabel(c)).toBe("prod-large · 1 CPU, 2Gi, 100Gi disk");
  });

  it("falls back to field names, then to sets nothing", () => {
    expect(classOptionLabel(cls("tols", { tolerations: [{ key: "a" }], ingressClassName: "nginx", podLabels: { a: "b" } }))).toBe(
      "tols · tolerations, pod labels +1",
    );
    expect(classOptionLabel(cls("empty", {}))).toBe("empty · sets nothing");
  });
});

describe("classSettings", () => {
  it("lists each set field and marks resources and storage as replaced by step 3", () => {
    const settings = classSettings({
      resources: { requests: { cpu: "2", memory: "4Gi" }, limits: { memory: "8Gi" } },
      persistence: { size: "50Gi" },
      nodeSelector: { workload: "jenkins" },
      jvmOpts: "-Xmx2g",
    });
    expect(settings.map((s) => s.field)).toEqual(["Resources", "Storage", "Node selector", "JVM options"]);
    expect(settings[0]).toEqual({
      field: "Resources",
      value: "requests cpu 2, memory 4Gi · limits memory 8Gi",
      replacedByWizard: true,
    });
    expect(settings[1].replacedByWizard).toBe(true);
    expect(settings[2]).toEqual({ field: "Node selector", value: "workload=jenkins", replacedByWizard: false });
    expect(settings[3].replacedByWizard).toBe(false);
  });
});
