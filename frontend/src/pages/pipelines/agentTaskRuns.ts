// The reads of the runs of an agent task. The run list has no state filter and
// no read of one run, so a reader that needs certain runs walks the pages. Each
// walk ends after RUN_WALK_PAGES pages.
import type { QueryKey } from "@tanstack/react-query";
import { approveAssistantApproval, denyAssistantApproval, listAgentTaskRuns } from "../../api/client";
import { labelFor } from "../../components/assistant/labels";
import { ApiError } from "../../hooks/useApi";
import type { AgentTask, AgentTaskRun } from "../../types/agentTask";
import type { AssistantApproval } from "../../types/assistant";
import { isLiveRun, refusalText } from "./agentTaskText";

/** RUN_WALK_LIMIT is the largest page that the server answers. */
const RUN_WALK_LIMIT = 200;
/** RUN_WALK_PAGES bounds a walk of the run list. */
export const RUN_WALK_PAGES = 5;
/** RUN_REFRESH_MS is the interval of a run read while a run has not ended. */
export const RUN_REFRESH_MS = 5000;
/** TASK_REFRESH_MS is the interval of the task read, and of the run list when no run is live. */
export const TASK_REFRESH_MS = 30_000;
/** START_WAIT_MS bounds the wait for the run of a start. A start can give no run, for example when the task changes first. */
export const START_WAIT_MS = 60_000;

/** walkRuns calls visit for each page, newest first. It ends when visit answers true. It answers false when older runs remain unread. */
async function walkRuns(task: AgentTask, visit: (runs: AgentTaskRun[]) => boolean): Promise<boolean> {
  let cursor: string | undefined;
  for (let page = 0; page < RUN_WALK_PAGES; page++) {
    const got = await listAgentTaskRuns(task.tenant, task.name, task.namespace, cursor, RUN_WALK_LIMIT);
    if (visit(got.items) || !got.nextCursor) return true;
    cursor = got.nextCursor;
  }
  return false;
}

/** findRun answers the row of one run, or null when the walk does not reach it. */
export async function findRun(task: AgentTask, id: string): Promise<AgentTaskRun | null> {
  let found: AgentTaskRun | null = null;
  await walkRuns(task, (runs) => {
    found = runs.find((r) => r.id === id) ?? null;
    return found !== null;
  });
  return found;
}

/** listWaitingRuns answers the runs that wait for approval. complete is false when older runs remain unread. */
export async function listWaitingRuns(task: AgentTask): Promise<{ runs: AgentTaskRun[]; complete: boolean }> {
  const runs: AgentTaskRun[] = [];
  const complete = await walkRuns(task, (page) => {
    runs.push(...page.filter((r) => r.state === "waiting_approval"));
    return false;
  });
  return { runs, complete };
}

/** StartedRequest is the start that this page made, and the time of the start. */
export interface StartedRequest {
  requestId: string;
  at: number;
}

/** pullRequestPollMs is the interval of the reads of one pull request. A run that works, or a live row, or a start with no row yet, reads at RUN_REFRESH_MS. */
export function pullRequestPollMs(
  rows: { items: AgentTaskRun[] } | undefined,
  activeRun: string | undefined,
  started: StartedRequest | null,
  now: number,
): number {
  if (activeRun) return RUN_REFRESH_MS;
  // A row can be live before the detail names it. The two reads then agree at the fast interval.
  if ((rows?.items ?? []).some(isLiveRun)) return RUN_REFRESH_MS;
  const waits = started !== null && now - started.at < START_WAIT_MS && !(rows?.items ?? []).some((r) => r.requestId === started.requestId);
  return waits ? RUN_REFRESH_MS : TASK_REFRESH_MS;
}

const TASK_RUNS_KEY = "agent-task-runs";

/** taskRunKeys are the query keys of the runs of one task. A change of a run refreshes all of them. */
export const taskRunKeys = {
  all: (t: AgentTask) => [TASK_RUNS_KEY, t.tenant, t.namespace, t.name] as const,
  list: (t: AgentTask) => [...taskRunKeys.all(t), "list"] as const,
  run: (t: AgentTask, id: string) => [...taskRunKeys.all(t), "run", id] as const,
  detail: (t: AgentTask, id: string) => [...taskRunKeys.all(t), "detail", id] as const,
  pullRequest: (t: AgentTask, n: number) => [...taskRunKeys.all(t), "pull-request", n] as const,
  approvals: (t: AgentTask) => [...taskRunKeys.all(t), "approvals"] as const,
};

/** isTaskRunKey answers true for a key of taskRunKeys of one task, in any namespace. A build names a task with no namespace. */
export function isTaskRunKey(key: QueryKey, tenant: string, name: string): boolean {
  return key[0] === TASK_RUNS_KEY && key[1] === tenant && key[3] === name;
}

/** The outcome of one decision. */
export interface DecisionOutcome {
  text: string;
  failed: boolean;
}

/** decideTaskApproval approves with the reason null, and else denies. It never rejects: a refusal is an outcome. */
export async function decideTaskApproval(a: AssistantApproval, reason: string | null): Promise<DecisionOutcome> {
  try {
    if (reason !== null) {
      await denyAssistantApproval(a.id, { reason });
      return { text: "The approval is denied.", failed: false };
    }
    const { result } = await approveAssistantApproval(a.id);
    return { text: result.isError ? result.content : openedText(a.tool), failed: result.isError };
  } catch (err) {
    return { text: decisionError(err), failed: true };
  }
}

/** openedText is the notice after a push. A follow-up only adds commits. */
function openedText(tool: string): string {
  return tool === "update_pull_request" ? "The commits are on the pull request." : "The pull request is open.";
}

/** pushingText is the text while a push runs. */
export function pushingText(tool: string): string {
  return tool === "update_pull_request" ? "Varroa pushes the commits to the pull request…" : "Varroa pushes the branch and opens the pull request…";
}

/** decisionError names the refusal of a decision. A 409 with the code assistant_busy means that another decision runs. */
function decisionError(err: unknown): string {
  if (!(err instanceof ApiError)) return "The decision was refused.";
  if (err.status === 409 && err.code === "assistant_busy") return "Another person is approving this run.";
  if (err.code === "approval_expired") return "This approval expired.";
  if (err.code === "kill_switch") return labelFor("errorCodes", "kill_switch");
  if (err.status === 404) return "This approval is not available.";
  return refusalText(err, "The decision was refused.");
}
