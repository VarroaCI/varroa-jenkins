import {
  Ban,
  Check,
  Circle,
  LoaderCircle,
  Pause,
  SkipForward,
  TriangleAlert,
  X,
  type LucideIcon,
} from "lucide-react";

export type StageTone = "ok" | "bad" | "warn" | "idle" | "info";

export interface StageStatus {
  label: string;
  tone: StageTone;
  /** The shape names the status, so the colour is never the only signal. */
  icon: LucideIcon;
  running: boolean;
  /** True for a stage that did not run, so it has no time to show. */
  notRun: boolean;
}

const STATUSES: Record<string, Omit<StageStatus, "running" | "notRun">> = {
  SUCCESS: { label: "Passed", tone: "ok", icon: Check },
  UNSTABLE: { label: "Unstable", tone: "warn", icon: TriangleAlert },
  FAILURE: { label: "Failed", tone: "bad", icon: X },
  ABORTED: { label: "Aborted", tone: "idle", icon: Ban },
  NOT_BUILT: { label: "Not built", tone: "idle", icon: SkipForward },
  SKIPPED: { label: "Skipped", tone: "idle", icon: SkipForward },
  NOT_EXECUTED: { label: "Not executed", tone: "idle", icon: SkipForward },
  PAUSED: { label: "Paused", tone: "warn", icon: Pause },
};

// An older record holds NOT_BUILT for a stage that did not run.
const NOT_RUN = new Set(["SKIPPED", "NOT_EXECUTED", "NOT_BUILT"]);

/**
 * Reads the record store's stage status as an open set. An empty status is a
 * stage with no row yet. An unknown value keeps the raw string as its label,
 * so the page never hides the data.
 */
export function describeStageStatus(status: string | undefined): StageStatus {
  if (!status) return { label: "Queued", tone: "idle", icon: Circle, running: false, notRun: true };
  if (status === "IN_PROGRESS") {
    return { label: "Running", tone: "info", icon: LoaderCircle, running: true, notRun: false };
  }
  const known = STATUSES[status] ?? { label: status, tone: "idle", icon: Circle };
  return { ...known, running: false, notRun: NOT_RUN.has(status) };
}
