import { useEffect, useMemo, useRef, useState } from "react";
import type { RunLogStageEvent, RunStage } from "../../types";
import { describeStageStatus, type StageStatus } from "./stageStatus";

/** The subset of useEventStream's frame shape that the stage tree reads. */
export interface StageFrameEvent {
  type: string;
  data: unknown;
}

/** One stage of the rail, with its nested stages and the values its row shows. */
export interface StageNode {
  id: string;
  name: string;
  /** The status code of the record. status is its meaning. */
  code: string;
  status: StageStatus;
  /** True for a branch of a parallel block. */
  parallel: boolean;
  startMs?: number;
  /** Undefined when the record holds no time for the stage. */
  durationMs?: number;
  /** The first line of the stage's stored error. */
  error?: string;
  /** The same line, on the deepest stage that holds it only. */
  reason?: string;
  children: StageNode[];
}

export interface FlatStage {
  node: StageNode;
  depth: number;
}

export interface StageTree {
  /** The top-level stages, in start order. */
  nodes: StageNode[];
  /** Every node, each parent before its children. */
  flat: FlatStage[];
  /** Maps every stage id of the record to the node that shows it. A merged branch has two ids. */
  owner: ReadonlyMap<string, StageNode>;
}

/** One entry of the rail: a stage, or the heading of a group of like stages. */
export type RailItem =
  | { kind: "stage"; flat: FlatStage }
  | { kind: "fold"; key: string; stages: StageNode[]; open: boolean };

const BRANCH_PREFIX = /^Branch: /;
/** A run with more top-level stages than this folds its groups of like stages. */
const FOLD_OVER = 12;
const FOLD_MIN = 3;

function parseTime(v: string | undefined): number | undefined {
  const t = v ? Date.parse(v) : NaN;
  return Number.isNaN(t) ? undefined : t;
}

/**
 * Orders stages by start time, then by stage id. A stage with no start time
 * sorts last. Jenkins stage ids are flow node numbers, so they compare as numbers.
 */
function byStart(a: RunStage, b: RunStage): number {
  const at = parseTime(a.startedAt) ?? Infinity;
  const bt = parseTime(b.startedAt) ?? Infinity;
  return at === bt ? a.stageId.localeCompare(b.stageId, undefined, { numeric: true }) : at - bt;
}

/**
 * The time a stage took. The API omits a zero duration, and a stage that the
 * completion of the run closed has none, so the end time gives it. now is
 * undefined for a finished run, where no open stage counts on.
 */
function durationOf(s: RunStage, status: StageStatus, now: number | undefined): number | undefined {
  if (status.notRun) return undefined;
  const start = parseTime(s.startedAt);
  if (status.running) {
    return start === undefined || now === undefined ? undefined : Math.max(0, now - start);
  }
  if (s.durationMs !== undefined) return s.durationMs;
  const end = parseTime(s.endedAt);
  return start === undefined || end === undefined ? undefined : Math.max(0, end - start);
}

export function flattenStages(nodes: readonly StageNode[], depth = 0): FlatStage[] {
  return nodes.flatMap((node) => [{ node, depth }, ...flattenStages(node.children, depth + 1)]);
}

const stageName = (s: RunStage) => s.name.replace(BRANCH_PREFIX, "");

/**
 * Reports whether a row is a parallel branch that holds one stage of the same
 * name. The two rows are one node, the node of the stage.
 */
export function isMergedBranch(row: RunStage, children: readonly RunStage[]): boolean {
  return row.nodeType === "parallel" && children.length === 1 && stageName(children[0]) === stageName(row);
}

/**
 * Builds the stage tree. A stage whose parent the list does not hold shows at
 * the top level. A parallel branch that holds one stage of the same name is
 * one node, the node of that stage, because a declarative pipeline writes both.
 */
export function buildStageTree(stages: readonly RunStage[], now?: number): StageTree {
  const ids = new Set(stages.map((s) => s.stageId));
  const kids = new Map<string, RunStage[]>();
  for (const s of stages) {
    const key = s.parentId && ids.has(s.parentId) ? s.parentId : "";
    const list = kids.get(key);
    if (list) list.push(s);
    else kids.set(key, [s]);
  }
  const owner = new Map<string, StageNode>();
  const make = (s: RunStage): StageNode => {
    const status = describeStageStatus(s.status);
    const error = s.error?.trim().split("\n")[0].trim() || undefined;
    const rows = kids.get(s.stageId) ?? [];
    const children = rows.sort(byStart).map(make);
    // A parent repeats the error of its child, so the deepest stage states it.
    const deepest = (list: StageNode[]) => !flattenStages(list).some((f) => f.node.reason);

    if (isMergedBranch(s, rows)) {
      // The node keeps the facts of the stage. Declarative also ends the branch
      // of a skipped stage with the error of an earlier stage.
      children[0].parallel = true;
      owner.set(s.stageId, children[0]);
      return children[0];
    }
    const node: StageNode = {
      id: s.stageId,
      name: stageName(s),
      code: s.status,
      status,
      parallel: s.nodeType === "parallel",
      startMs: parseTime(s.startedAt),
      durationMs: durationOf(s, status, now),
      error,
      reason: deepest(children) ? error : undefined,
      children,
    };
    owner.set(node.id, node);
    return node;
  };
  const nodes = (kids.get("") ?? []).sort(byStart).map(make);
  return { nodes, flat: flattenStages(nodes), owner };
}

/**
 * The stage to mark while the log names none: the last running stage, else
 * the first stage, where the log of a finished run opens.
 */
export function fallbackStage(flat: readonly FlatStage[]): StageNode | undefined {
  return (flat.filter((f) => f.node.status.running).slice(-1)[0] ?? flat[0])?.node;
}

/** The kind of group a top-level stage can join, or "" for a stage that always shows. */
function groupKind(node: StageNode): string {
  const { label, tone, notRun } = node.status;
  if (tone !== "ok" && !notRun) return "";
  return flattenStages([node]).every((f) => f.node.status.label === label) ? label : "";
}

/**
 * Lists the entries of the rail. In a long run, neighbours that all passed,
 * or that all did not run, become one group. An open group keeps its heading
 * and shows its stages after it.
 */
export function railItems(nodes: readonly StageNode[], opened: ReadonlySet<string>): RailItem[] {
  const out: RailItem[] = [];
  const show = (list: StageNode[]) => {
    for (const flat of flattenStages(list)) out.push({ kind: "stage", flat });
  };
  let i = 0;
  while (i < nodes.length) {
    const kind = groupKind(nodes[i]);
    let end = i + 1;
    while (kind !== "" && end < nodes.length && groupKind(nodes[end]) === kind) end++;
    const stages = nodes.slice(i, end);
    if (nodes.length > FOLD_OVER && stages.length >= FOLD_MIN) {
      const open = opened.has(stages[0].id);
      out.push({ kind: "fold", key: stages[0].id, stages, open });
      if (open) show(stages);
    } else {
      show(stages);
    }
    i = end;
  }
  return out;
}

/** The time that a set of stages covers, or undefined when none holds a time. */
export function timeSpan(nodes: readonly StageNode[]): { start: number; duration: number } | undefined {
  let start = Infinity;
  let end = -Infinity;
  for (const n of nodes) {
    if (n.startMs === undefined || n.durationMs === undefined) continue;
    start = Math.min(start, n.startMs);
    end = Math.max(end, n.startMs + n.durationMs);
  }
  return end === -Infinity ? undefined : { start, duration: end - start };
}

/** Applies one live "stage" frame onto the stage list: add or update by stageId. */
function mergeStageEvent(prev: RunStage[], ev: RunLogStageEvent): RunStage[] {
  const idx = prev.findIndex((s) => s.stageId === ev.stageId);
  if (idx === -1) return [...prev, { stageId: ev.stageId, name: ev.name, status: ev.status }];
  const next = prev.slice();
  next[idx] = { ...next[idx], status: ev.status, name: ev.name || next[idx].name };
  return next;
}

/**
 * The stage tree of the run record plus the live stage frames. The record is
 * the newest state at mount, so only the frames after it apply. A new record
 * replaces the merge.
 */
export function useStageTree(
  stages: RunStage[],
  frames: readonly StageFrameEvent[],
  version: number,
  terminal: boolean,
): StageTree {
  const [merged, setMerged] = useState(stages);
  const [now, setNow] = useState(() => Date.now());
  const appliedRef = useRef(frames.length);
  // The count belongs to one frame list. A swapped list starts the count over.
  const countedRef = useRef(frames);

  useEffect(() => setMerged(stages), [stages]);

  // One render can carry a burst of frames, so this reads each frame it has
  // not read yet, in order.
  useEffect(() => {
    if (countedRef.current !== frames) {
      countedRef.current = frames;
      appliedRef.current = 0;
    }
    const pending = frames.slice(appliedRef.current);
    appliedRef.current = frames.length;
    if (terminal) return;
    const events = pending.filter((f) => f.type === "stage").map((f) => f.data as RunLogStageEvent);
    if (events.length > 0) setMerged((prev) => events.reduce(mergeStageEvent, prev));
  }, [version, frames, terminal]);

  useEffect(() => {
    if (terminal) return;
    const timer = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(timer);
  }, [terminal]);

  return useMemo(() => buildStageTree(merged, terminal ? undefined : now), [merged, now, terminal]);
}
