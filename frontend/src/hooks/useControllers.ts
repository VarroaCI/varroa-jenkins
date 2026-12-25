import { useQuery } from "@tanstack/react-query";
import { bffFetch } from "./useApi";
import type { PendingApproval, PendingRestart, PendingPluginRoll, PluginRoll, ReconciliationPolicy, ControllerObservability, PendingDeletion, LiveDrift, ReconcileBlocked, RolloutStatus, ApplyResult, PodOverrides, ResourceOverlay, ProbesSpec, ControllerSpec, ControllerAttention } from "../types";

const enc = (s: string) => encodeURIComponent(s);

export interface ControllerListItem {
  cluster: string;
  name: string;
  namespace: string;
  phase: string;
  endpoint: string;
  miteConnected: boolean;
  miteVersion?: string;
  // version is the desired Jenkins version (spec.version); jenkinsVersion is the
  // actual running version. A drift badge is shown when they differ (#242).
  version?: string;
  jenkinsVersion?: string;
  jenkinsHealth?: string;
  composedBundleRef?: { name: string; namespace?: string };
  /**
   * The bundle the controller is actually using, resolved server-side.
   * Read-only, and separate from composedBundleRef because that field is PATCHed
   * back when attaching or detaching — resolving into it would silently pin a
   * zero-config controller to the starter bundle on the next save.
   */
  effectiveBundle?: { name: string; namespace: string; builtIn: boolean };
  routingMode?: "subdomain" | "path";
  /** Mirrors v1alpha1.IsHeadless. When true, endpoint is always the empty string. */
  headless?: boolean;
  appliedBundleHash?: string;
  rolloutWave?: number;
  attention?: ControllerAttention;
  /** The changes that wait for an approval. Absent when none waits, and for a sleeping controller. */
  pendingApprovals?: PendingApproval[];
  /** Last mite heartbeat, RFC3339 UTC. Absent when no mite has ever reported. */
  lastSeen?: string;
  /** Mirrors v1alpha1.IsCell. Always present. */
  kind: ControllerKind;
  /** The varroa.dev/cell-pool label. Absent while no label is set. */
  cellPool?: string;
  /**
   * The length of status.cell.tenants, never of appliedTenants. Absent for
   * a controller that is not a cell. Zero is a real value, so the field is
   * present for an empty cell.
   */
  tenantCount?: number;
  /**
   * The same effective cap the cell usage read resolves. Absent for a
   * controller that is not a cell.
   */
  maxTenants?: number;
  /** status.cell.warm. Absent for a controller that is not a cell. */
  warm?: boolean;
  /** metadata.creationTimestamp, RFC 3339. Present for every controller. */
  createdAt: string;
  /** status.cell.unreadySince, RFC 3339. Absent while the cell is ready. */
  unreadySince?: string;
}

/** Whether a controller runs as a cell or as a stateful controller. */
export type ControllerKind = "cell" | "stateful";

/**
 * The controller detail's projection of status.cell. It carries no
 * rehydration key: the operator keeps that list internal, and no surface
 * reads it.
 */
/** One tenant job that requested a script signature the sandbox refused. */
export interface CellSignatureRequester {
  tenant?: string;
  jobPath: string;
  buildNumber?: number;
  runId?: string;
}

/** One script signature the sandbox refused in a cell and no operator approved. */
export interface CellPendingSignature {
  signature: string;
  dangerous?: boolean;
  requesters?: CellSignatureRequester[];
}

export interface CellStatusProjection {
  tenants?: string[];
  warm?: boolean;
  /** Operator-written state. No API accepts a write to it. */
  evacuate?: boolean;
  unreadySince?: string;
  rolledAt?: string;
  /**
   * The placed tenants that have an applied folder on the cell after its
   * last items walk. A draining tenant never enters it. A tenant named in
   * tenants and absent here has no folder building yet.
   */
  appliedTenants?: string[];
  tenantWarnings?: { tenant: string; reason: string; message: string }[];
  instance?: string;
  previousInstance?: string;
  previousInstanceLastSeen?: string;
  /** Script signatures the sandbox refused and no operator approved. */
  pendingSignatures?: CellPendingSignature[];
  /** The number of pending signatures. It can exceed the list length. */
  pendingSignaturesTotal?: number;
}

/** One cluster's answer to the controllers fan-out. ok:false means its rows are absent. */
export interface ClusterFanoutStatus {
  name: string;
  ok: boolean;
  error?: string;
}

interface ControllersListBody {
  items: ControllerListItem[];
  clusters?: ClusterFanoutStatus[];
}

const fetchControllerList = () => bffFetch<ControllersListBody>("/controllers");

/** useControllers reads GET /controllers on a 15-second refetch. enabled:false sends no read. */
export function useControllers(enabled = true) {
  return useQuery({
    queryKey: ["controllers"],
    queryFn: fetchControllerList,
    select: (r) => r.items,
    refetchInterval: 15_000,
    enabled,
  });
}

/** The clusters whose controllers did not arrive in the last list. Shares the controllers cache. */
export function useControllerFanoutFailures() {
  return useQuery({
    queryKey: ["controllers"],
    queryFn: fetchControllerList,
    select: (r) => (r.clusters ?? []).filter((c) => !c.ok),
    refetchInterval: 15_000,
  });
}

export interface ControllerDetail {
  /**
   * The controller's full spec, projected verbatim by the BFF so the spec
   * editor can render and diff it. The flattened fields below remain for
   * older consumers.
   */
  spec: ControllerSpec;
  cluster: string;
  name: string;
  namespace: string;
  phase: string;
  endpoint: string;
  version: string;
  powerState?: string;
  /**
   * Whether the controller is currently hibernated (status.hibernated).
   * Hibernation is a status fact, not a power state: spec.powerState only
   * ever carries Running or Stopped.
   */
  hibernated?: boolean;
  /** When the controller was last hibernated (status.hibernatedAt, RFC 3339). */
  hibernatedAt?: string;
  miteConnected: boolean;
  miteVersion?: string;
  jenkinsVersion?: string;
  jenkinsHealth?: string;
  lastSeen?: string;
  certExpiry?: string;
  desiredStateHash?: string;
  configHash?: string;
  rbacHash?: string;
  reconciliationPolicy?: ReconciliationPolicy;
  pendingRestart?: PendingRestart;
  pendingPluginRoll?: PendingPluginRoll;
  /** The plugin roll that waits or runs. Absent when no roll is due. */
  pluginRoll?: PluginRoll;
  pendingItemDeletions?: PendingDeletion[];
  firstConnectedAt?: string;
  lastReconciledAt?: string;
  composedBundleRef?: { name: string; namespace?: string };
  /**
   * The bundle the controller is actually using, resolved server-side.
   * Read-only, and separate from composedBundleRef because that field is PATCHed
   * back when attaching or detaching — resolving into it would silently pin a
   * zero-config controller to the starter bundle on the next save.
   */
  effectiveBundle?: { name: string; namespace: string; builtIn: boolean };
  // Resource override knobs (pre-populate the overlay editor when editing).
  podOverrides?: PodOverrides;
  probes?: ProbesSpec;
  resourceOverlay?: ResourceOverlay;
  observability?: ControllerObservability;
  routingMode?: "subdomain" | "path";
  /** Mirrors v1alpha1.IsHeadless. When true, endpoint is always the empty string. */
  headless?: boolean;
  lastApplyResult?: ApplyResult;
  applyHistory?: ApplyResult[];
  liveDrift?: LiveDrift;
  rollout?: RolloutStatus;
  appliedBundleHash?: string;
  // reconcileBlocked projects the ConditionReconcileBlocked condition (C3).
  // Always present on the detail contract (never nil server-side), so required.
  reconcileBlocked: ReconcileBlocked;
  attention?: ControllerAttention;
  // versionStatus projects the version-roll (A) and upgrade-guard (B) conditions.
  versionStatus?: {
    rollPending?: boolean;
    rollReason?: string;
    rollMessage?: string;
    upgradeBlocked?: boolean;
    blockedReason?: string;
    blockedMessage?: string;
  };
  // miteImageStatus projects the actually-running mite image and whether it
  // is stale vs. the operator-desired image (detect-stale-mite-images, C2).
  miteImageStatus?: {
    image?: string;
    stale?: boolean;
  };
  // pluginConflict projects the ConditionPluginConflict condition (C4) — reused,
  // not a new condition; surfaces the existing plugin-pin-vs-lock check.
  pluginConflict?: { active?: boolean; reason?: string; message?: string };
  // pluginInventory is the bounded plugin inventory summary from Controller.status.
  pluginInventory?: PluginInventorySummary;
  // unappliedRemovals names requested spec removals (explicit nulls) that did
  // not take effect because another field manager still owns the field. Present
  // only on the PATCH response, and only when at least one removal was blocked —
  // an empty or absent array leaves the ordinary success path unchanged.
  unappliedRemovals?: UnappliedRemoval[];
  // provisioningStep names the credited provisioning step that runs now: an image
  // pull or the plugin download. Absent when no such step runs.
  provisioningStep?: { step: "imagePull" | "pluginDownload"; message: string };
  // Controller conditions from the CRD status (e.g. HibernationCronTriggersSkipped).
  conditions?: Array<{ type: string; status: string; reason?: string; message?: string; lastTransitionTime?: string }>;
  /** Mirrors v1alpha1.IsCell. Always present. The Cell tab reads this field. */
  kind: ControllerKind;
  /** status.cell, without the rehydration key. Absent for a stateful controller. */
  cell?: CellStatusProjection;
}

export interface PluginInventorySummary {
  hash: string;
  collectedAt?: string;
  observedAt?: string;
  source: string;
  stale: boolean;
  degraded: boolean;
  bootstrapApproximate: boolean;
  optionalEdgesDropped: boolean;
  truncated: boolean;
  total: number;
  counts?: Record<string, number>;
  drift?: PluginInventoryDriftEntry[];
  versionDrift?: PluginInventoryDriftEntry[];
  driftTruncated: boolean;
  pendingCollect?: { commandId: string; issuedAt: string } | null;
}

export interface PluginInventoryDriftEntry {
  name: string;
  version?: string;
  class?: string;
  verdict?: string;
  message?: string;
}

// UnappliedRemoval names one requested spec removal (an explicit JSON null)
// that did not take effect: another field manager still owns the field, so
// server-side apply retained it. Surfaced on the PATCH response only, and only
// when at least one removal was blocked.
export interface UnappliedRemoval {
  field: string;
}

export function useController(cluster: string, namespace: string, name: string) {
  return useQuery({
    queryKey: ["controller", cluster, namespace, name],
    queryFn: () =>
      bffFetch<ControllerDetail>(
        `/clusters/${enc(cluster)}/controllers/${enc(namespace)}/${enc(name)}`,
      ),
    refetchInterval: 15_000,
  });
}
