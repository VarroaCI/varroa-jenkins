// The pure rules of the task runs of a build. The run record gives one entry for
// each task run that the build started. An entry can hold the required fields
// alone, for a reader who may not read the tenant of the task.
import type { RunAgentTask } from "../../types";
import { labelFor, own } from "../../components/assistant/labels";
import { plural } from "../../lib/plural";
import { enclosuresOf } from "./pipelineLayout";
import type { StageTone } from "./stageStatus";
import type { StageNode, StageTree } from "./stageTree";

/** A stage shows the state of this many task runs, and then the count of the others. */
export const TASK_LINES = 3;
/** A preview shows this many keys of a map, or items of a list. */
const PREVIEW_ITEMS = 12;
/** A preview cuts each value at this many characters. */
const PREVIEW_CHARS = 200;

export interface TaskGroups {
  /** The entries of each node, by the id of the node. The entries that wait for an approval come first. */
  byStage: ReadonlyMap<string, readonly RunAgentTask[]>;
  /** The entries whose stage the record does not hold. */
  outside: readonly RunAgentTask[];
}

/** NEW_TASK_RUNS is the text of each control that starts a new build. */
export const NEW_TASK_RUNS = "The new build starts new task runs.";

/** taskName is the name of the task with no tenant. A build names the task of another tenant as "<tenant>/<name>". */
export const taskName = (e: Pick<RunAgentTask, "task">) => e.task.slice(e.task.indexOf("/") + 1);

/** entryKey names one entry in its build. */
export const entryKey = (e: RunAgentTask) => `${e.stepId}-${e.attempt}`;

const waits = (e: RunAgentTask) => e.state === "waiting_approval";

/** namesAttempt answers true for an entry that names its step and its attempt. */
const namesAttempt = (e: RunAgentTask) => !!e.stepId && e.attempt >= 1;

/**
 * presentEntries leaves out each skipped entry that has a later attempt of the same step.
 * Any other entry stays, so a live task run always shows. An entry that does not name its
 * step or its attempt also stays, and it hides no other entry.
 */
function presentEntries(entries: readonly RunAgentTask[]): RunAgentTask[] {
  const last = new Map<string, number>();
  for (const e of entries.filter(namesAttempt)) last.set(e.stepId, Math.max(e.attempt, last.get(e.stepId) ?? 0));
  return entries.filter((e) => e.state !== "skipped" || !namesAttempt(e) || e.attempt === last.get(e.stepId));
}

/** groupTasks puts each present entry on the node of its stage. stages maps each stage id of the record to its node. */
export function groupTasks(
  entries: readonly RunAgentTask[],
  stages: ReadonlyMap<string, Pick<StageNode, "id">>,
): TaskGroups {
  const byStage = new Map<string, RunAgentTask[]>();
  const outside: RunAgentTask[] = [];
  const present = presentEntries(entries);
  for (const e of [...present.filter(waits), ...present.filter((e) => !waits(e))]) {
    const node = stages.get(e.stageId);
    if (!node) outside.push(e);
    else if (byStage.has(node.id)) byStage.get(node.id)!.push(e);
    else byStage.set(node.id, [e]);
  }
  return { byStage, outside };
}

/** The labels of a start with no task run. No session has these states. */
const START_LABELS: Record<string, string> = { pending: "Starting", start_lost: "Did not start" };

const TONES: Record<string, StageTone> = {
  running: "info",
  waiting_approval: "warn",
  completed: "ok",
  failed: "bad",
  start_lost: "bad",
};

/** taskState names a state and its tone. */
export function taskState(state: string): { label: string; tone: StageTone } {
  return { label: own(START_LABELS, state) ?? labelFor("sessionStates", state), tone: own(TONES, state) ?? "idle" };
}

/** taskStateText is the state of an entry, with its skip reason or its error. */
export function taskStateText(e: RunAgentTask): string {
  const why = taskReason(e);
  return why ? `${taskState(e.state).label}: ${why}` : taskState(e.state).label;
}

/** taskReason is the text of the skip reason or of the error code. */
export function taskReason(e: RunAgentTask): string {
  if (e.skipReason) return labelFor("skipReasons", e.skipReason);
  return e.errorCode ? labelFor("streamErrorCodes", e.errorCode) : "";
}

/** attemptText names an attempt after the first one. It says nothing of the state of an earlier attempt. */
export const attemptText = ({ attempt }: Pick<RunAgentTask, "attempt">) =>
  attempt > 1 ? `${attempt}, after ${plural(attempt - 1, "earlier attempt", "earlier attempts")}` : "";

/** isShortEntry answers true for an entry of a reader who may not read the task run. */
export const isShortEntry = (e: RunAgentTask) => e.runId === undefined;

/** The start mode never changes, also after a join. A short entry holds none. */
const isStarted = (e: RunAgentTask) => e.startMode === "started";

/** isLiveTask answers true for a task run that has not ended. */
export const isLiveTask = (e: RunAgentTask) => e.state === "running" || waits(e);

/** liveTaskCounts counts the live entries by their wait mode. unknown counts the entries that do not hold it. */
export function liveTaskCounts(entries: readonly RunAgentTask[]): { waited: number; started: number; unknown: number } {
  const live = entries.filter(isLiveTask);
  return {
    waited: live.filter((e) => e.waited === true).length,
    started: live.filter((e) => e.waited === false).length,
    unknown: live.filter((e) => e.waited === undefined).length,
  };
}

/** hangingTasks gives the task runs that hang below their stage in an ended build. waited does not decide this. */
export function hangingTasks(tasks: TaskGroups): ReadonlyMap<string, readonly RunAgentTask[]> {
  const started = [...tasks.byStage].map(([id, entries]) => [id, entries.filter(isStarted)] as const);
  return new Map(started.filter(([, entries]) => entries.length > 0));
}

/** stillRunning counts the started task runs of an ended build that have not ended. */
export const stillRunning = (entries: readonly RunAgentTask[]) => entries.filter((e) => isStarted(e) && isLiveTask(e)).length;

/** waitsForPerson answers true while the build waits for an approval of a task run. */
export const waitsForPerson = (entries: readonly RunAgentTask[]) => entries.some((e) => waits(e) && e.waited === true);

/** The task marks of a stage, as primitive values for a memo component. */
export interface TaskMarks {
  /** True for a stage with a task run, also when no state line shows. */
  hasTask: boolean;
  /** The states of the first entries, as the JSON of a list. Empty for no state line. stateList reads it. */
  states: string;
  /** The count of the entries past the last state line. An entry that hangs does not count. */
  more: number;
  /** The accessible text of all entries. */
  text: string;
}

/** stateList reads TaskMarks.states. */
export const stateList = (states: string): string[] => (states === "" ? [] : (JSON.parse(states) as string[]));

const NO_MARKS: TaskMarks = { hasTask: false, states: "", more: 0, text: "" };

/** taskMarks gives the state lines of a stage. An entry of hanging has its own box, so it has no line. The text names it. */
export function taskMarks(entries: readonly RunAgentTask[] | undefined, hanging: readonly RunAgentTask[] = []): TaskMarks {
  if (!entries?.length) return NO_MARKS;
  const lines = entries.filter((e) => !hanging.includes(e));
  return {
    hasTask: true,
    states: lines.length === 0 ? "" : JSON.stringify(lines.slice(0, TASK_LINES).map((e) => e.state)),
    more: Math.max(0, lines.length - TASK_LINES),
    text: `${plural(entries.length, "agent task", "agent tasks")}: ${entries.map((e) => `${e.task} ${taskStateText(e).replace(/\.$/, "")}`).join(", ")}`,
  };
}

/** The task runs that a closed control hides. */
export interface HiddenTasks {
  count: number;
  /** True when one of them waits for an approval. */
  waits: boolean;
  text: string;
}

/** hiddenTasks sums the entries that one closed control hides. */
export function hiddenTasks(hidden: readonly RunAgentTask[]): HiddenTasks {
  const waiting = hidden.some(waits);
  const count = plural(hidden.length, "agent task", "agent tasks");
  return {
    count: hidden.length,
    waits: waiting,
    text: hidden.length === 0 ? "" : waiting ? `${count} inside, waiting for approval` : `${count} inside`,
  };
}

/** hiddenByControl groups the entries of the graph by the outermost closed control around their stage. */
export function hiddenByControl(tasks: TaskGroups, tree: StageTree, open: ReadonlySet<string>): ReadonlyMap<string, HiddenTasks> {
  const groups = new Map<string, RunAgentTask[]>();
  for (const [id, entries] of tasks.byStage) {
    const closed = enclosuresOf(tree, tree.owner.get(id)).find((e) => !open.has(e.key));
    if (closed) groups.set(closed.key, [...(groups.get(closed.key) ?? []), ...entries]);
  }
  return new Map([...groups].map(([key, entries]) => [key, hiddenTasks(entries)]));
}

/** The part of a result that a preview shows. more counts the keys or the items that it leaves out. */
export type ResultPreview =
  | { kind: "map"; rows: [string, string][]; more: number }
  | { kind: "list"; items: string[]; more: number }
  | { kind: "value"; text: string };

function valueText(value: unknown): string {
  const text = typeof value === "string" ? value : JSON.stringify(value);
  const chars = Array.from(text);
  return chars.length > PREVIEW_CHARS ? `${chars.slice(0, PREVIEW_CHARS).join("")}…` : text;
}

/** resultPreview cuts a result to the part that the page shows. */
export function resultPreview(value: unknown): ResultPreview {
  if (Array.isArray(value)) {
    return { kind: "list", items: value.slice(0, PREVIEW_ITEMS).map(valueText), more: Math.max(0, value.length - PREVIEW_ITEMS) };
  }
  if (typeof value === "object" && value !== null) {
    const rows = Object.entries(value);
    return {
      kind: "map",
      rows: rows.slice(0, PREVIEW_ITEMS).map(([k, v]) => [valueText(k), valueText(v)]),
      more: Math.max(0, rows.length - PREVIEW_ITEMS),
    };
  }
  return { kind: "value", text: valueText(value) };
}
