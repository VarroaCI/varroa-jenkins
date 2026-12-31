// Labels for every state, skip reason, error code, and HTTP code the
// assistant returns. missingLabels reports any value with no label, so a
// test fails when the registry grows past the copy. It also builds the footer
// state line and token line.
import type {
  AssistantApprovalState,
  AssistantErrorCode,
  AssistantSessionState,
  AssistantSkipReason,
  RunNoteErrorCode,
  StreamErrorCode,
  TaskActor,
} from "../../types/assistant";

/** A1_VALUES lists every value of the A1 registry the drawer must label. */
export const A1_VALUES = {
  sessionStates: ["running", "waiting_approval", "completed", "failed", "cancelled", "skipped", "expired"] as AssistantSessionState[],
  skipReasons: ["budget_day", "kill_switch", "data_sharing_none", "provider_unavailable", "sandbox_unavailable", "concurrency", "runs_day", "fork", "not_permitted", "not_own_pull_request", "pull_request_closed", "pull_request_busy", "follow_up_limit"] as AssistantSkipReason[],
  errorCodes: [
    "assistant_disabled", "assistant_key_unavailable", "assistant_off", "assistant_busy", "prompt_not_startable", "kill_switch",
    "approval_expired", "tenant_agent_session", "agent_task_session", "record_store_unreachable",
  ] as AssistantErrorCode[],
  httpCodes: [
    "assistant_disabled", "assistant_key_unavailable", "assistant_off", "assistant_busy", "prompt_not_startable", "kill_switch",
    "approval_expired", "tenant_agent_session", "agent_task_session", "record_store_unreachable", "note_too_long", "note_session_invalid",
  ] as (AssistantErrorCode | RunNoteErrorCode)[],
  streamErrorCodes: [
    "budget_session", "budget_day", "steps", "kill_switch", "provider_error", "session_key_missing", "lease_lost", "data_level_lowered", "data_level_unchecked",
    "deadline", "exit_nonzero", "branch_moved", "base_changed", "branch_gone", "pull_request_closed",
    "sandbox_lost", "start_failed", "bundle_refused", "forge_failed", "finish_failed",
  ] as StreamErrorCode[],
  approvalStates: ["pending", "approved", "denied", "expired"] as AssistantApprovalState[],
};

export const STATE_LABELS: Record<AssistantSessionState, string> = {
  running: "Running",
  waiting_approval: "Waiting for approval",
  completed: "Completed",
  failed: "Failed",
  cancelled: "Cancelled",
  skipped: "Skipped",
  expired: "Expired",
};

export const SKIP_LABELS: Record<AssistantSkipReason, string> = {
  budget_day: "The daily token budget is spent.",
  kill_switch: "The assistant is paused.",
  data_sharing_none: "Data sharing is off for this tenant.",
  provider_unavailable: "The model provider is unavailable.",
  sandbox_unavailable: "No sandbox was available.",
  concurrency: "The task has too many runs at the same time.",
  runs_day: "The daily run limit of the task is reached.",
  fork: "The pull request is from a fork.",
  not_permitted: "The author of the comment has no confirmed write permission.",
  not_own_pull_request: "This task did not open the pull request.",
  pull_request_closed: "The pull request is closed or merged.",
  pull_request_busy: "Another run of the pull request is active.",
  follow_up_limit: "Three automatic rounds ran. The pull request waits for a person.",
};

export const ERROR_LABELS: Record<AssistantErrorCode, string> = {
  assistant_disabled: "The assistant is not enabled on this install.",
  assistant_key_unavailable: "Your model key is not available in this login.",
  assistant_off: "You have the assistant switched off.",
  assistant_busy: "You have too many conversations running. Wait for one to finish.",
  prompt_not_startable: "This prompt cannot start here.",
  kill_switch: "The assistant is paused by an administrator.",
  approval_expired: "This approval expired. Ask the assistant again.",
  tenant_agent_session: "A Tenant agent session takes no messages.",
  agent_task_session: "A run of an agent task takes no messages.",
  record_store_unreachable: "The record store does not answer. Try again when it answers.",
};

/** STREAM_ERROR_LABELS labels the code of an error event on the stream. */
export const STREAM_ERROR_LABELS: Record<StreamErrorCode, string> = {
  budget_session: "The session token budget is spent.",
  budget_day: "The daily token budget is spent.",
  steps: "The session reached its step limit.",
  kill_switch: "The assistant is paused.",
  provider_error: "The model provider answered with an error.",
  session_key_missing: "The session has no provider key.",
  lease_lost: "The session lost its run. An approved tool may have run.",
  data_level_lowered: "The data level of this session was lowered. Start a new conversation.",
  data_level_unchecked: "The data level of this session could not be checked. No model call ran. Start a new conversation.",
  deadline: "The run reached its timeout.",
  exit_nonzero: "The command failed.",
  branch_moved: "Another person pushed to the branch of the pull request.",
  base_changed: "The pull request has another target branch now.",
  branch_gone: "The branch of the pull request is gone.",
  pull_request_closed: "The pull request is closed or merged.",
  sandbox_lost: "The sandbox stopped during the run.",
  start_failed: "The sandbox did not start.",
  bundle_refused: "Varroa refused the commits of the run.",
  forge_failed: "The forge, its credential, or the size of the repository stopped the pull request.",
  finish_failed: "A fault of Varroa stopped the pull request.",
};

export const HTTP_LABELS: Record<AssistantErrorCode | RunNoteErrorCode, string> = {
  ...ERROR_LABELS,
  note_too_long: "The note is longer than 16384 bytes.",
  note_session_invalid: "This conversation cannot write a note on this build.",
};

export const APPROVAL_LABELS: Record<AssistantApprovalState, string> = {
  pending: "Awaiting approval",
  approved: "Approved",
  denied: "Denied",
  expired: "Expired",
};

const TABLES = {
  sessionStates: STATE_LABELS,
  skipReasons: SKIP_LABELS,
  errorCodes: ERROR_LABELS,
  streamErrorCodes: STREAM_ERROR_LABELS,
  httpCodes: HTTP_LABELS,
  approvalStates: APPROVAL_LABELS,
} as const;

export type LabelKind = keyof typeof TABLES;

/** own reads a key that the table itself holds. An inherited name, such as "constructor", is no key. */
export function own<T>(table: Record<string, T>, key: string): T | undefined {
  return Object.prototype.hasOwnProperty.call(table, key) ? table[key] : undefined;
}

/** labelFor returns the copy for a value, or the value itself when none is set. */
export function labelFor(kind: LabelKind, value: string): string {
  return own(TABLES[kind] as Record<string, string>, value) ?? value;
}

/** actorText names who decided or cancelled. A build that the caller can read is an object. */
export function actorText(actor: TaskActor): string {
  if (typeof actor === "string") return actor;
  const job = actor.job ?? actor.tenant;
  return actor.buildNumber === undefined ? `the build of ${job}` : `the build ${job} #${actor.buildNumber}`;
}

/** stateLine is the footer state text. A skipped session also names its skip reason. */
export function stateLine(state: string | null, skipReason: string | null): string {
  if (!state) return "No session";
  const text = `State: ${labelFor("sessionStates", state)}`;
  return state === "skipped" && skipReason ? `${text} · ${labelFor("skipReasons", skipReason)}` : text;
}

/** tokenLine is the footer text of the session token counts. An estimate carries a mark. */
export function tokenLine(promptTokens: number, completionTokens: number, estimated: boolean): string {
  const text = `Tokens: ${promptTokens} prompt · ${completionTokens} completion`;
  return estimated ? `${text} (estimated)` : text;
}

/** missingLabels lists "kind:value" for each registry value with no label. */
export function missingLabels(): string[] {
  const missing: string[] = [];
  for (const kind of Object.keys(A1_VALUES) as (keyof typeof A1_VALUES)[]) {
    const table = TABLES[kind] as Record<string, string>;
    for (const value of A1_VALUES[kind] as string[]) {
      if (!table[value]) missing.push(`${kind}:${value}`);
    }
  }
  return missing;
}
