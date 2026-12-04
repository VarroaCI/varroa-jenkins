// controllerConditions holds the one polarity table for controller status
// conditions. A condition's tone sets its dot colour and decides whether the
// Diagnostics panel lists it as a problem.

export type ConditionTone = "ok" | "warn" | "bad" | "neutral";

export interface ConditionLike {
  type: string;
  status: string;
  reason?: string;
  message?: string;
  lastTransitionTime?: string;
}

// Positive types: True is healthy, False is a problem.
const POSITIVE_TYPES = new Set([
  "Ready",
  "MiteConnected",
  "BundleResolved",
  "ClassResolved",
  "CellReady",
  "PoolLibraries",
  "PoolMail",
  "PoolGiteaServers",
]);

// Neutral types describe a process, not a health verdict. They are always neutral.
const NEUTRAL_TYPES = new Set([
  "Provisioning",
  "ProvisioningStep",
  "OverlayActive",
  "WarmPool",
  "ArtifactStorage",
  "NoExternalURL",
]);

// Every other type is a problem when True. These types are bad when True. The
// rest of the other types are warn when True.
const BAD_WHEN_TRUE = new Set([
  "Failed",
  "ReconcileBlocked",
  "JenkinsBootFailed",
  "PluginRollFailed",
  "ConfigApplyFailed",
  "BundleFailed",
  "PluginConflict",
  "VersionUpgradeBlocked",
  "Degraded",
]);

// Phases in which the controller is asleep on purpose. The operator writes
// Ready=False when it enters one of them, and it never clears MiteConnected,
// so a False positive condition there describes a sleep, not a fault.
const SLEEPING_PHASES = new Set(["Hibernated", "Stopped"]);

// conditionTone returns the tone of one condition. phase is the controller
// phase: in a sleeping phase a False positive condition is neutral, not bad.
export function conditionTone(c: Pick<ConditionLike, "type" | "status">, phase?: string): ConditionTone {
  if (NEUTRAL_TYPES.has(c.type)) return "neutral";
  if (POSITIVE_TYPES.has(c.type)) {
    if (c.status === "True") return "ok";
    if (c.status === "False") return phase && SLEEPING_PHASES.has(phase) ? "neutral" : "bad";
    return "warn";
  }
  if (c.status === "True") return BAD_WHEN_TRUE.has(c.type) ? "bad" : "warn";
  if (c.status === "False") return "ok";
  return "warn";
}

// needsLook reports whether the Diagnostics panel lists a condition as a problem.
export function needsLook(c: Pick<ConditionLike, "type" | "status">, phase?: string): boolean {
  const tone = conditionTone(c, phase);
  return tone === "bad" || tone === "warn";
}

// jenkinsBootFailed reports whether the controller has a True JenkinsBootFailed condition.
export function jenkinsBootFailed(ctrl: { conditions?: ConditionLike[] }): boolean {
  return (ctrl.conditions ?? []).some((c) => c.type === "JenkinsBootFailed" && c.status === "True");
}
