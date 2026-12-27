import { describe, it, expect } from "vitest";
import {
  roleBindingOwner,
  roleBindingOwnerLabel,
  roleBindingOwnerRoute,
  roleBindingOwnerSummary,
  type RoleBindingOwner,
} from "./roleBindingOwner";
import { FEATURES_OFF } from "../context/FeaturesContext";
import type { Features, ObjectMeta, VarroaRoleBindingSpec } from "../types";

const TA_NAME = "tenantagent-0eb3bb0eec318ce4";
const BS_NAME = "broodschedule-de59698b5963b41984ed191b495eeae7fd55f8d8a1eb7876";

const taLabels = {
  "varroa.dev/tenant-agent": "true",
  "varroa.dev/tenant-agent-namespace": "ns-a",
  "varroa.dev/tenant-agent-name": "agent-a",
};

const TASK_NAME = "agenttask-0eb3bb0eec318ce4";
const taskLabels = {
  "varroa.dev/agent-task": "true",
  "varroa.dev/agent-task-namespace": "ns-a",
  "varroa.dev/agent-task-name": "nightly update",
};

const bsAnnotations = {
  "varroa.dev/broodschedule-namespace": "ns-a",
  "varroa.dev/broodschedule-name": "nightly",
};

const on: Features = { ...FEATURES_OFF, agentTasks: true };

describe("roleBindingOwner", () => {
  it("returns the TenantAgent for its labels and derived name", () => {
    expect(roleBindingOwner({ name: TA_NAME, labels: taLabels }, on)).toEqual({
      kind: "TenantAgent",
      namespace: "ns-a",
      name: "agent-a",
    });
  });

  it("returns the AgentTask for its labels and derived name only", () => {
    expect(roleBindingOwner({ name: TASK_NAME, labels: taskLabels }, on)).toEqual({
      kind: "AgentTask",
      namespace: "ns-a",
      name: "nightly update",
    });
    // With the feature off, no operator writes the binding again.
    expect(roleBindingOwner({ name: TASK_NAME, labels: taskLabels }, FEATURES_OFF)).toBeNull();
    expect(roleBindingOwner({ name: "copy-of-task", labels: taskLabels }, on)).toBeNull();
    expect(roleBindingOwner({ name: `${TASK_NAME}0`, labels: taskLabels }, on)).toBeNull();
    expect(roleBindingOwner({ name: TASK_NAME, labels: { ...taskLabels, "varroa.dev/agent-task": "false" } }, on)).toBeNull();
    expect(roleBindingOwner({ name: TASK_NAME, labels: { ...taskLabels, "varroa.dev/agent-task-name": "" } }, on)).toBeNull();
  });

  it("returns the BroodSchedule for its annotations and derived name", () => {
    expect(roleBindingOwner({ name: BS_NAME, annotations: bsAnnotations }, on)).toEqual({
      kind: "BroodSchedule",
      namespace: "ns-a",
      name: "nightly",
    });
  });

  it("returns null for undefined metadata", () => {
    expect(roleBindingOwner(undefined, on)).toBeNull();
  });

  it("returns null when tenant-agent is not true", () => {
    expect(roleBindingOwner({ name: TA_NAME, labels: { ...taLabels, "varroa.dev/tenant-agent": "false" } }, on)).toBeNull();
  });

  it("returns null for a missing or empty namespace", () => {
    expect(roleBindingOwner({ name: TA_NAME, labels: { ...taLabels, "varroa.dev/tenant-agent-namespace": "" } }, on)).toBeNull();
    const { "varroa.dev/tenant-agent-namespace": _ns, ...noNs } = taLabels;
    expect(roleBindingOwner({ name: TA_NAME, labels: noNs }, on)).toBeNull();
  });

  it("returns null for a renamed copy that keeps the labels", () => {
    expect(roleBindingOwner({ name: "copy-of-agent", labels: taLabels }, on)).toBeNull();
    expect(roleBindingOwner({ name: "copy-of-schedule", annotations: bsAnnotations }, on)).toBeNull();
  });

  it("returns null for an uppercase hash", () => {
    expect(roleBindingOwner({ name: "tenantagent-0EB3BB0EEC318CE4", labels: taLabels }, on)).toBeNull();
  });

  it("returns null for a 15-character TenantAgent hash", () => {
    expect(roleBindingOwner({ name: "tenantagent-0eb3bb0eec318ce", labels: taLabels }, on)).toBeNull();
  });

  it("returns null for a 47-character BroodSchedule hash", () => {
    expect(roleBindingOwner({ name: BS_NAME.slice(0, -1), annotations: bsAnnotations }, on)).toBeNull();
  });

  it("returns null when BroodSchedule keys are labels, not annotations", () => {
    const labels = {
      "varroa.dev/broodschedule-namespace": "ns-a",
      "varroa.dev/broodschedule-name": "nightly",
    };
    expect(roleBindingOwner({ name: BS_NAME, labels } as ObjectMeta, on)).toBeNull();
  });
});

describe("roleBindingOwnerLabel", () => {
  it("names the kind and the object", () => {
    const ta: RoleBindingOwner = { kind: "TenantAgent", namespace: "ns-a", name: "agent-a" };
    const bs: RoleBindingOwner = { kind: "BroodSchedule", namespace: "ns-a", name: "nightly" };
    expect(roleBindingOwnerLabel(ta)).toBe("Tenant agent: ns-a/agent-a");
    expect(roleBindingOwnerLabel(bs)).toBe("Brood schedule: ns-a/nightly");
    const task: RoleBindingOwner = { kind: "AgentTask", namespace: "ns-a", name: "update" };
    expect(roleBindingOwnerLabel(task)).toBe("Agent task: ns-a/update");
    expect(roleBindingOwnerSummary(task)).toBe(
      "The operator writes this binding for the agent task ns-a/update. Change the AgentTask object instead.",
    );
  });
});

describe("roleBindingOwnerRoute", () => {
  const bs: RoleBindingOwner = { kind: "BroodSchedule", namespace: "ns-a", name: "nightly" };
  const ta: RoleBindingOwner = { kind: "TenantAgent", namespace: "ns-a", name: "agent-a" };

  it("routes a BroodSchedule to its detail page", () => {
    expect(roleBindingOwnerRoute(bs)).toBe("/brood-schedules/ns-a/nightly");
  });

  it("routes a TenantAgent with one tenant to its agent page", () => {
    const spec: VarroaRoleBindingSpec = {
      subjects: [],
      roleRef: "developer",
      scope: { tenants: [{ name: "tenant-a" }] },
    };
    expect(roleBindingOwnerRoute(ta, spec)).toBe("/pipelines/tenant-a/agent");
  });

  it("returns null for a TenantAgent with no scope", () => {
    expect(roleBindingOwnerRoute(ta, { subjects: [], roleRef: "developer" })).toBeNull();
  });

  it("routes an AgentTask with one tenant to its page and namespace", () => {
    const task: RoleBindingOwner = { kind: "AgentTask", namespace: "ns-a", name: "nightly update" };
    const spec: VarroaRoleBindingSpec = { subjects: [], roleRef: "developer", scope: { tenants: [{ name: "tenant-a" }] } };
    expect(roleBindingOwnerRoute(task, spec)).toBe(
      "/pipelines/tenant-a/tasks/nightly%20update?namespace=ns-a",
    );
    expect(roleBindingOwnerRoute(task, { subjects: [], roleRef: "developer" })).toBeNull();
  });
});
