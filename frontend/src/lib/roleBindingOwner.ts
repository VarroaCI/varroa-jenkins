import type { Features, ObjectMeta, VarroaRoleBindingSpec } from "../types";

/** TENANT_AGENT_LABEL marks a binding that the operator writes for a TenantAgent. */
export const TENANT_AGENT_LABEL = "varroa.dev/tenant-agent";
/** TENANT_AGENT_NAMESPACE_LABEL names the namespace of the TenantAgent. */
export const TENANT_AGENT_NAMESPACE_LABEL = "varroa.dev/tenant-agent-namespace";
/** TENANT_AGENT_NAME_LABEL names the TenantAgent. */
export const TENANT_AGENT_NAME_LABEL = "varroa.dev/tenant-agent-name";
/** AGENT_TASK_LABEL marks a binding that the operator writes for an AgentTask. */
export const AGENT_TASK_LABEL = "varroa.dev/agent-task";
/** AGENT_TASK_NAMESPACE_LABEL names the namespace of the AgentTask. */
export const AGENT_TASK_NAMESPACE_LABEL = "varroa.dev/agent-task-namespace";
/** AGENT_TASK_NAME_LABEL names the AgentTask. */
export const AGENT_TASK_NAME_LABEL = "varroa.dev/agent-task-name";
/** BROOD_SCHEDULE_NAMESPACE_ANNOTATION names the namespace of the BroodSchedule. */
export const BROOD_SCHEDULE_NAMESPACE_ANNOTATION = "varroa.dev/broodschedule-namespace";
/** BROOD_SCHEDULE_NAME_ANNOTATION names the BroodSchedule. */
export const BROOD_SCHEDULE_NAME_ANNOTATION = "varroa.dev/broodschedule-name";

/**
 * TENANT_AGENT_BINDING_NAME matches the name that the operator derives for a
 * TenantAgent binding: "tenantagent-" and 16 hex characters. This check does
 * not verify the hash. The server rule v1alpha1.VarroaRoleBindingOwner is the
 * authority.
 */
const TENANT_AGENT_BINDING_NAME = /^tenantagent-[0-9a-f]{16}$/;

/**
 * AGENT_TASK_BINDING_NAME matches the name that the operator derives for an
 * AgentTask binding: "agenttask-" and 16 hex characters. This check does not
 * verify the hash. The server rule v1alpha1.VarroaRoleBindingOwner is the
 * authority.
 */
const AGENT_TASK_BINDING_NAME = /^agenttask-[0-9a-f]{16}$/;

/**
 * BROOD_SCHEDULE_BINDING_NAME matches the name that the operator derives for a
 * BroodSchedule binding: "broodschedule-" and 48 hex characters. This check
 * does not verify the hash. The server rule v1alpha1.VarroaRoleBindingOwner is
 * the authority.
 */
const BROOD_SCHEDULE_BINDING_NAME = /^broodschedule-[0-9a-f]{48}$/;

/** RoleBindingOwnerKind is the kind of object whose reconciler writes a binding. */
export type RoleBindingOwnerKind = "TenantAgent" | "AgentTask" | "BroodSchedule";

/** RoleBindingOwner names the object whose reconciler writes a VarroaRoleBinding. */
export interface RoleBindingOwner {
  kind: RoleBindingOwnerKind;
  namespace: string;
  name: string;
}

/**
 * roleBindingOwner returns the TenantAgent, the AgentTask, or the BroodSchedule
 * that writes a binding, or null. A TenantAgent and an AgentTask each need three
 * labels and a derived name. A BroodSchedule needs its two annotations and a
 * derived name. A copy that keeps the labels or the annotations under another
 * name is not owned.
 * With agent tasks off, no operator writes an AgentTask binding, so a binding
 * that stayed has no owner.
 */
export function roleBindingOwner(metadata: ObjectMeta | undefined, features: Features): RoleBindingOwner | null {
  if (!metadata) return null;
  const labels = metadata.labels ?? {};
  const annotations = metadata.annotations ?? {};
  const taNamespace = labels[TENANT_AGENT_NAMESPACE_LABEL];
  const taName = labels[TENANT_AGENT_NAME_LABEL];
  if (labels[TENANT_AGENT_LABEL] === "true" && taNamespace && taName && TENANT_AGENT_BINDING_NAME.test(metadata.name)) {
    return { kind: "TenantAgent", namespace: taNamespace, name: taName };
  }
  const taskNamespace = labels[AGENT_TASK_NAMESPACE_LABEL];
  const taskName = labels[AGENT_TASK_NAME_LABEL];
  if (
    features.agentTasks &&
    labels[AGENT_TASK_LABEL] === "true" &&
    taskNamespace &&
    taskName &&
    AGENT_TASK_BINDING_NAME.test(metadata.name)
  ) {
    return { kind: "AgentTask", namespace: taskNamespace, name: taskName };
  }
  const bsNamespace = annotations[BROOD_SCHEDULE_NAMESPACE_ANNOTATION];
  const bsName = annotations[BROOD_SCHEDULE_NAME_ANNOTATION];
  if (bsNamespace && bsName && BROOD_SCHEDULE_BINDING_NAME.test(metadata.name)) {
    return { kind: "BroodSchedule", namespace: bsNamespace, name: bsName };
  }
  return null;
}

/** roleBindingOwnerRef returns the owner as "namespace/name". */
export function roleBindingOwnerRef(owner: RoleBindingOwner): string {
  return `${owner.namespace}/${owner.name}`;
}

/** OWNER_TEXT holds the copy of each owner kind: the badge, the object in a sentence, and the object to change. */
const OWNER_TEXT: Record<RoleBindingOwnerKind, { badge: string; noun: string; advice: string }> = {
  TenantAgent: { badge: "Tenant agent", noun: "the Tenant agent", advice: "Change the TenantAgent object instead." },
  AgentTask: { badge: "Agent task", noun: "the agent task", advice: "Change the AgentTask object instead." },
  BroodSchedule: { badge: "Brood schedule", noun: "the brood schedule", advice: "Change the BroodSchedule instead." },
};

/** roleBindingOwnerLabel returns the owner with its kind, for a badge. */
export function roleBindingOwnerLabel(owner: RoleBindingOwner): string {
  return `${OWNER_TEXT[owner.kind].badge}: ${roleBindingOwnerRef(owner)}`;
}

/** roleBindingOwnerNoun returns the object as the note names it. */
export function roleBindingOwnerNoun(owner: RoleBindingOwner): string {
  return OWNER_TEXT[owner.kind].noun;
}

/** roleBindingOwnerAdvice tells the reader which object to change. */
export function roleBindingOwnerAdvice(owner: RoleBindingOwner): string {
  return OWNER_TEXT[owner.kind].advice;
}

/** roleBindingOwnerSummary returns one line that names the owner. A badge shows it as its title. */
export function roleBindingOwnerSummary(owner: RoleBindingOwner): string {
  return `The operator writes this binding for ${roleBindingOwnerNoun(owner)} ${roleBindingOwnerRef(owner)}. ${roleBindingOwnerAdvice(owner)}`;
}

/**
 * roleBindingOwnerRoute returns the page of the owner, or null when no page
 * shows it. A TenantAgent and an AgentTask link to a page only when the binding
 * names exactly one Tenant.
 */
export function roleBindingOwnerRoute(owner: RoleBindingOwner, spec?: VarroaRoleBindingSpec): string | null {
  if (owner.kind === "BroodSchedule") {
    return `/brood-schedules/${encodeURIComponent(owner.namespace)}/${encodeURIComponent(owner.name)}`;
  }
  const tenants = spec?.scope?.tenants ?? [];
  if (tenants.length !== 1) return null;
  const base = `/pipelines/${encodeURIComponent(tenants[0].name)}`;
  if (owner.kind === "TenantAgent") return `${base}/agent`;
  return `${base}/tasks/${encodeURIComponent(owner.name)}?namespace=${encodeURIComponent(owner.namespace)}`;
}
