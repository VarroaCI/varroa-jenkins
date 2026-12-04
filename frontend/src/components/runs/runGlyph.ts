/**
 * RUN_STATUSES lists every run status the API answers. It mirrors the
 * runs.status constants in internal/recordstore/ingest_common.go, and
 * runGlyph.test.ts fails when the two lists differ.
 */
export const RUN_STATUSES = ["QUEUED", "RUNNING", "COMPLETED", "DUPLICATE"] as const;

/** RunStatus is one run status the API answers. */
export type RunStatus = (typeof RUN_STATUSES)[number];

/**
 * RUN_RESULTS lists every runs.result value. The CHECK constraint runs_result_check holds the same list.
 */
export const RUN_RESULTS = ["SUCCESS", "FAILURE", "UNSTABLE", "ABORTED", "INTERRUPTED", "NOT_BUILT", "TRIGGER_FAILED"] as const;

/** RunResult is one finished result of a run. */
export type RunResult = (typeof RUN_RESULTS)[number];

/** RunGlyph names the state a run shows as its status mark. */
export type RunGlyph =
  | "success"
  | "failure"
  | "unstable"
  | "aborted"
  | "notBuilt"
  | "notStarted"
  | "interrupted"
  | "running"
  | "queued"
  | "waiting"
  | "duplicate"
  | "other";

/**
 * RunTone is the colour family of a run state on a surface that colours a
 * word or a fill. RunGlyphMark colours each glyph with a class of its tone.
 */
export type RunTone = "ok" | "bad" | "warn" | "idle" | "info";

/** RunState is the part of a run that sets its status mark. */
export interface RunState {
  status: string;
  result?: string;
  pendingInput?: boolean;
}

/**
 * STATUS_GLYPH gives each status its mark. A COMPLETED run takes the mark
 * of its result, so it maps to null. A DUPLICATE run keeps its own mark
 * even when it stores a result.
 */
const STATUS_GLYPH: Record<RunStatus, RunGlyph | null> = {
  QUEUED: "queued",
  RUNNING: "running",
  COMPLETED: null,
  DUPLICATE: "duplicate",
};

/** TERMINAL_STATUS is true for a status that no later build event changes. */
const TERMINAL_STATUS: Record<RunStatus, boolean> = {
  QUEUED: false,
  RUNNING: false,
  COMPLETED: true,
  DUPLICATE: true,
};

function isRunStatus(status: string): status is RunStatus {
  return (RUN_STATUSES as readonly string[]).includes(status);
}

/**
 * isTerminalRunStatus is true for COMPLETED and DUPLICATE. A terminal run
 * shows no spinner and no Cancel, and a page stops polling its record. An
 * unknown status is not terminal.
 */
export function isTerminalRunStatus(status: string): boolean {
  return isRunStatus(status) && TERMINAL_STATUS[status];
}

/** DUPLICATE_RUN_NOTE explains a DUPLICATE run where a surface has room for a sentence. */
export const DUPLICATE_RUN_NOTE =
  "Another run of the same trigger or revision was already live. Varroa stopped this run.";

/** runGlyph answers the status mark of a run. A pending input outranks the status. */
export function runGlyph(r: RunState): RunGlyph {
  if (r.pendingInput) return "waiting";
  const byStatus = isRunStatus(r.status) ? STATUS_GLYPH[r.status] : null;
  if (byStatus) return byStatus;
  switch (r.result) {
    case "SUCCESS":
      return "success";
    case "FAILURE":
      return "failure";
    case "TRIGGER_FAILED":
      return "notStarted";
    case "UNSTABLE":
      return "unstable";
    case "ABORTED":
      return "aborted";
    case "NOT_BUILT":
      return "notBuilt";
    case "INTERRUPTED":
      return "interrupted";
    default:
      return "other";
  }
}

/**
 * RUN_GLYPHS is the one record of each run state: its word, its tone, and
 * its mark. Every run surface reads its word, colour and mark from here.
 * The get_run MCP view repeats the word and the tone, and a frontend test
 * fails when the two differ.
 */
const RUN_GLYPHS: Record<RunGlyph, { label: string; tone: RunTone; mark: string }> = {
  success: { label: "Passed", tone: "ok", mark: "✓" },
  failure: { label: "Failed", tone: "bad", mark: "✕" },
  unstable: { label: "Unstable", tone: "warn", mark: "!" },
  aborted: { label: "Aborted", tone: "idle", mark: "–" },
  notBuilt: { label: "Not built", tone: "idle", mark: "·" },
  notStarted: { label: "Not started", tone: "warn", mark: "⊘" },
  interrupted: { label: "Interrupted", tone: "warn", mark: "‖" },
  running: { label: "Running", tone: "info", mark: "●" },
  queued: { label: "Queued", tone: "idle", mark: "○" },
  waiting: { label: "Waiting for input", tone: "warn", mark: "?" },
  duplicate: { label: "Duplicate", tone: "idle", mark: "=" },
  other: { label: "Other", tone: "idle", mark: "·" },
};

/**
 * runGlyphLabel names a glyph for assistive technology and for the reader.
 * Every run surface takes its state word from this function.
 */
export function runGlyphLabel(g: RunGlyph): string {
  return RUN_GLYPHS[g].label;
}

/** runTone answers the colour family of a glyph. */
export function runTone(g: RunGlyph): RunTone {
  return RUN_GLYPHS[g].tone;
}

/** runGlyphChar answers the mark character of a glyph. */
export function runGlyphChar(g: RunGlyph): string {
  return RUN_GLYPHS[g].mark;
}

/**
 * runLabel names the state of a run in words. A state with no glyph of its
 * own keeps its raw result, or else its raw status, so no value is hidden.
 */
export function runLabel(r: RunState): string {
  const glyph = runGlyph(r);
  return glyph === "other" ? r.result || r.status : runGlyphLabel(glyph);
}

/** runResultLabel names one finished result, such as a Result filter option. */
export function runResultLabel(result: string): string {
  return runLabel({ status: "COMPLETED", result });
}
