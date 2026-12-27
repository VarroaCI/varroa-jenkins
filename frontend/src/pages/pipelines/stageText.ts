import { formatDuration } from "./JobTree";
import type { StageNode } from "./stageTree";

/** The longest stage name that a node of the graph shows whole. */
const NAME_MAX = 22;
/** The longest error line that a node of the graph shows whole. */
const REASON_MAX = 30;

/** The duration text of a stage. A stage that did not run has none. */
export function timeText(n: Pick<StageNode, "status" | "durationMs">): string {
  return n.status.notRun ? "" : formatDuration(n.durationMs);
}

/**
 * The accessible name of a stage: its name, its status word, its duration, and
 * its reason. The list and the graph both use it.
 */
export function describeStage(n: Pick<StageNode, "name" | "status" | "durationMs" | "reason">): string {
  const parts = [n.status.label, timeText(n)].filter(Boolean).join(", ");
  return `${n.name}: ${parts}${n.reason ? `. ${n.reason}` : ""}`;
}

function cut(text: string, max: number): string {
  const chars = Array.from(text);
  return chars.length > max ? `${chars.slice(0, max - 1).join("").trimEnd()}…` : text;
}

export const cutName = (name: string) => cut(name, NAME_MAX);
export const cutReason = (reason: string) => cut(reason, REASON_MAX);
