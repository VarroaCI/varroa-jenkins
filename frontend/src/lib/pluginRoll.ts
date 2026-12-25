import type { ControllerDetail } from "../hooks/useControllers";

/**
 * What a plugin roll waits for. "approval" is the only wait that an approval
 * ends. "none" is a roll that nothing holds: it starts or runs.
 */
export type PluginRollWait =
  | "approval" | "pause" | "wave" | "gate" | "version" | "conflict" | "bundle" | "blocked" | "connect" | "none";

export interface PluginRollState {
  wait: PluginRollWait;
  /** True while the roll needs an approval, also when something else holds it. */
  needsApproval: boolean;
  /** The changed plugin lines. Empty when the operator names no line. */
  changes: string[];
  since?: string;
}

// A pass that ends with one of these reasons already ran the plugin roll check.
// Each other reason stops the pass before the roll.
const BLOCKS_AFTER_ROLL = new Set(["DesiredStatePushFailed", "HibernateTransitionFailed", "IngressCreateFailed"]);

// The message of the Provisioning condition when a plugin change started the
// pod roll. Each other cause writes another message.
const ROLL_MESSAGE = "re-provisioning to install plugin-set change";

/**
 * pluginRollState answers the plugin roll that waits or runs, and null when no
 * roll is due. A roll that waits for a rollout alone, and a roll that runs, show
 * only in the PluginInstallRequired condition. The PluginRollPending condition
 * is not read: a Connected pass does not raise it, and an approval does not end
 * it.
 */
export function pluginRollState(ctrl: ControllerDetail, asleep: boolean): PluginRollState | null {
  // Automatic mode needs no approval, but the first passes after a mode change
  // still hold the pending roll.
  const pending = ctrl.reconciliationPolicy?.mode === "automatic" ? undefined : ctrl.pendingPluginRoll;
  const condition = (type: string) => ctrl.conditions?.find((c) => c.type === type);
  const plugins = condition("PluginInstallRequired");
  const required = plugins?.status === "True" ? plugins : undefined;
  if (!pending && !required) return null;

  // The condition message is "<lines> — <cause>", and the cause can be absent.
  const [lines, cause = ""] = (required?.message ?? "").split(" — ");
  const state = (wait: PluginRollWait, source: typeof pending | null = pending): PluginRollState => ({
    wait,
    needsApproval: !!source,
    changes: (source ? source.changes ?? [] : lines.split(", ")).filter((c) => /^[+-]/.test(c)),
    since: source?.since ?? required?.lastTransitionTime,
  });

  // The conditions of a sleeping controller are stale.
  if (asleep) return pending ? state("approval") : null;

  const connected = ctrl.phase === "Connected";
  // A fault has its own banner, and a roll makes no progress then. An earlier
  // apply failure says nothing about the roll.
  const fault = ctrl.attention !== undefined && ctrl.attention.kind !== "applyFailed";
  // A roll that runs can still have the pending roll that it installs, or a
  // later one. The next Connected pass decides about the later one.
  if (required && !connected && !fault && condition("Provisioning")?.message === ROLL_MESSAGE) {
    return state("none", null);
  }

  if (condition("BundleFailed")?.status === "True" || condition("BundleResolved")?.status === "False") return state("bundle");
  if (ctrl.rollout?.paused) return state("pause");
  if (ctrl.rollout?.blocked) return state("wave");
  if (ctrl.versionStatus?.upgradeBlocked) return state("version");
  if (ctrl.pluginConflict?.active) return state("conflict");
  // A failed read of the rollout gates sets no rollout field. Only a Connected
  // pass writes the message, so it is stale in each other phase.
  if (connected && cause.startsWith("held")) return state("gate");
  if (!pending) return connected && !fault ? state("none") : null;
  if (ctrl.reconcileBlocked?.blocked && !BLOCKS_AFTER_ROLL.has(ctrl.reconcileBlocked.reason ?? "")) return state("blocked");
  // No pass of the phase Running rolls plugins.
  if (ctrl.phase === "Running") return state("connect");
  return state("approval");
}

/** removesPlugin reports whether a plugin leaves the list. A version change has a "+" and a "-" line. */
export function removesPlugin(changes: string[]): boolean {
  const id = (line: string) => line.slice(1).split(":")[0];
  const added = new Set(changes.filter((c) => c.startsWith("+")).map(id));
  return changes.some((c) => c.startsWith("-") && !added.has(id(c)));
}
