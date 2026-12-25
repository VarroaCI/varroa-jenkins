import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { approvePluginRoll } from "../api/client";
import { Button } from "../components/Button";
import { isAsleep } from "../components/DeliveryPipeline";
import { useToast } from "../components/Toast";
import { useAuth } from "../context/AuthContext";
import type { ControllerDetail } from "../hooks/useControllers";
import { canDoInNamespace } from "../hooks/usePermissions";
import { removesPlugin } from "../lib/pluginRoll";
import { refusalText } from "../lib/preflightRefusal";
import type { PluginRoll } from "../types";
import styles from "./ControllerDetail.module.css";

// A longer list folds, so a version profile change does not fill the page.
const MAX_INLINE_CHANGES = 8;

function waitText(roll: PluginRoll, waitingOn: string[]): string {
  const approval = roll.needsApproval ? " Then it needs an approval." : "";
  switch (roll.wait) {
    case "approval":
      return "The roll waits for an approval.";
    case "pause":
      return `The roll waits until the rollout of the bundle resumes.${approval}`;
    case "wave":
      return `The roll waits for the earlier rollout waves${waitingOn.length ? `: ${waitingOn.join(", ")}` : ""}.${approval}`;
    case "version":
      return `The roll waits until the Jenkins version is accepted.${approval}`;
    case "conflict":
      return `The roll waits until the plugin lock conflict is fixed.${approval}`;
    case "gate":
      return `The roll waits until the rollout gates can be read.${approval}`;
    case "bundle":
      return `The roll waits until the bundle resolves. The Diagnostics tab names the cause.${approval}`;
    case "updateCenter":
      return `The roll waits until the update center serves the plugins.${approval}`;
    case "blocked":
      return `The roll waits until the reconcile block ends.${approval}`;
    case "connect":
      return `The roll waits until the mite connects.${approval}`;
    case "none":
      return "The pod restarts to install the plugins.";
  }
}

// orderText names the approval to give first when a configuration change waits
// too. Each approval applies its own change only, except on a cell: a plugin
// roll starts a new cell pod, which gets the whole present content.
function orderText(ctrl: ControllerDetail, roll: PluginRoll): string {
  if (ctrl.kind === "cell") {
    const last = ctrl.lastApplyResult;
    const refused = last?.hash === ctrl.pendingRestart?.desiredStateHash && last?.sections?.some((s) => s.name === "config" && !s.ok);
    if (refused) {
      return "Jenkins refused the configuration change. If a plugin is missing, approve the plugin roll next.";
    }
    return "Approve the plugin roll to apply both changes. It starts a new pod of the cell, and that pod gets the configuration change with no other approval.";
  }
  if (removesPlugin(roll.changes ?? [])) {
    return "The roll removes a plugin. If the configuration change removes the settings of that plugin, approve that change first.";
  }
  return "Approve the plugin roll first. The configuration change can need the new plugins.";
}

function Changes({ roll }: { roll: PluginRoll }) {
  const changes = roll.changes ?? [];
  const since = roll.since ? `Detected ${new Date(roll.since).toLocaleString()} · ` : "";
  if (changes.length <= MAX_INLINE_CHANGES) {
    return (
      <div className={styles.pendingMeta}>
        {since}{changes.length ? `Changed: ${changes.join(", ")}` : "The plugin list changed"}
      </div>
    );
  }
  return (
    <details className={styles.pendingMeta}>
      <summary>{since}{changes.length} changed plugin lines</summary>
      <div>{changes.join(", ")}</div>
    </details>
  );
}

/**
 * PluginRollBanner shows a plugin roll that waits or runs. It has the form of
 * PendingRestartBanner. The approval shows only while it starts the roll.
 * The key drops an open confirm step when the pending roll changes.
 */
export function PluginRollBanner({ ctrl }: { ctrl: ControllerDetail }) {
  const roll = ctrl.pluginRoll;
  if (!roll) return null;
  return <Banner key={ctrl.pendingPluginRoll?.targetChecksum ?? ""} ctrl={ctrl} roll={roll} />;
}

function Banner({ ctrl, roll }: { ctrl: ControllerDetail; roll: PluginRoll }) {
  const { cluster, namespace, name } = ctrl;
  const { toast } = useToast();
  const { permissions } = useAuth();
  const queryClient = useQueryClient();
  const [confirming, setConfirming] = useState(false);
  const [approving, setApproving] = useState(false);

  const handleApprove = async () => {
    setApproving(true);
    try {
      await approvePluginRoll(cluster, namespace, name, ctrl.pendingPluginRoll?.targetChecksum);
      toast("Plugin roll approved");
    } catch (e) {
      toast(`Plugin roll approval failed: ${refusalText(e)}`);
    }
    // Read the controller again after a failure too: a refused approval means
    // that the pending roll is not the one on screen.
    queryClient.invalidateQueries({ queryKey: ["controller", cluster, namespace, name] });
    queryClient.invalidateQueries({ queryKey: ["controllers"] });
    setApproving(false);
    setConfirming(false);
  };

  const canApprove = roll.wait === "approval" && canDoInNamespace(permissions, namespace, "controllers", "approve-restart");
  const asleep = isAsleep(ctrl);

  return (
    <div className={styles.pendingBanner} data-testid="plugin-roll-banner">
      <div className={styles.pendingIcon}>{roll.wait === "none" ? "⟳" : "⚠"}</div>
      <div className={styles.pendingBody}>
        <div className={styles.pendingTitle}>
          {roll.wait === "none" ? "Plugin roll in progress" : "Plugin changes detected"}
        </div>
        <Changes roll={roll} />
        <div className={styles.pendingMeta}>{waitText(roll, ctrl.rollout?.waitingOn ?? [])}</div>
        {canApprove && !asleep && ctrl.pendingRestart?.wait === "approval" && (
          <div className={styles.pendingMeta}>{orderText(ctrl, roll)}</div>
        )}
        {canApprove && asleep && (
          <div className={styles.pendingMeta}>Start the controller before you approve the change.</div>
        )}
      </div>
      {canApprove && !asleep && (
        <div className={styles.pendingActions}>
          {!confirming ? (
            <Button size="sm" variant="primary" onClick={() => setConfirming(true)}>
              Approve plugin roll
            </Button>
          ) : (
            <div className={styles.restartConfirm}>
              <span className={styles.muted}>Restart Jenkins?</span>
              <Button size="sm" variant="primary" disabled={approving} onClick={handleApprove}>
                {approving ? "⟳ Approving..." : "Yes, approve"}
              </Button>
              <Button size="sm" variant="ghost" disabled={approving} onClick={() => setConfirming(false)}>
                Cancel
              </Button>
            </div>
          )}
        </div>
      )}
    </div>
  );
}
