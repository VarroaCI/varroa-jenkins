// Links and copy that the agent task surfaces share: the task list, the task
// page, the Tenant home card, and the Tasks tab of /agents.
import type { AgentTask, AgentTaskGrantReason, AgentTaskPullRequestState, AgentTaskRun, AgentTaskTrigger } from "../../types/agentTask";
import { ApiError } from "../../hooks/useApi";
import { WAITING_WORKER_LABEL } from "../../components/assistant/activity";
import { labelFor } from "../../components/assistant/labels";

/** tasksHref is the path of the task list of a tenant. */
export function tasksHref(tenant: string): string {
  return `/pipelines/${encodeURIComponent(tenant)}/tasks`;
}

/** taskHref is the path of a task page. It always names the namespace, because two namespaces can hold one task name. */
export function taskHref(
  task: Pick<AgentTask, "tenant" | "name" | "namespace">,
  params: { tab?: string; run?: string } = {},
): string {
  const q = new URLSearchParams({ namespace: task.namespace });
  if (params.tab) q.set("tab", params.tab);
  if (params.run) q.set("run", params.run);
  return `${tasksHref(task.tenant)}/${encodeURIComponent(task.name)}?${q.toString()}`;
}

const TRIGGER_LABELS: Record<AgentTaskTrigger["type"], string> = {
  manual: "Manual",
  cron: "Cron",
  webhook: "Webhook",
  forge: "Forge",
  platform: "Platform",
  pipeline: "Pipeline",
};

/** triggerText names a trigger with the value that selects its starts. */
export function triggerText(t: AgentTaskTrigger): string {
  const label = TRIGGER_LABELS[t.type] ?? t.type;
  if (t.type === "cron") return `${label}: ${t.schedule ?? ""}${t.timeZone ? ` (${t.timeZone})` : ""}`;
  if (t.type === "pipeline") return `${label}: ${t.jobs?.length ? t.jobs.join(", ") : "any job"}`;
  const parts = [t.events?.join(", "), t.repository, t.debounce && `debounce ${t.debounce}`].filter(Boolean);
  return parts.length > 0 ? `${label}: ${parts.join(" · ")}` : label;
}

/** GRANT_LABELS is the copy of the state of an unattended grant. */
export const GRANT_LABELS: Record<AgentTaskGrantReason, string> = {
  NotRequested: "Not requested",
  NotGranted: "Not granted",
  SpecChanged: "The task changed after the grant",
  PartiallyGranted: "Granted in part",
  Granted: "Granted",
};

/** runStateText names the state of a run, and the reason of a skipped or a failed run. A run that waits for a worker shows the wait. */
export function runStateText(run: Pick<AgentTaskRun, "state" | "skipReason" | "waitReason" | "errorCode">): string {
  if (run.waitReason) return WAITING_WORKER_LABEL;
  const state = labelFor("sessionStates", run.state);
  if (run.skipReason) return `${state} · ${labelFor("skipReasons", run.skipReason)}`;
  if (run.errorCode) return `${state} · ${labelFor("streamErrorCodes", run.errorCode)}`;
  return state;
}

/** isLiveRun answers true for a run that has not ended. */
export function isLiveRun(run: Pick<AgentTaskRun, "state">): boolean {
  return run.state === "running" || run.state === "waiting_approval";
}

/** waitsForApproval answers true when the newest run of the task waits for a person. */
export function waitsForApproval(task: AgentTask): boolean {
  return task.status.lastRun?.state === "waiting_approval";
}

/** needsPerson answers true for a task that shows first: it is not accepted, or its newest run waits for approval. */
export function needsPerson(task: AgentTask): boolean {
  return !task.acceptance.accepted || waitsForApproval(task);
}

/** CAUSE_LABELS is the copy of the cause of a run that changes an open pull request. */
export const CAUSE_LABELS: Record<string, string> = {
  request: "A person asked for changes",
  update: "Update from the target branch",
  conflict: "Conflict with the target branch",
  build_failed: "A build failed",
  changes_requested: "A review requested changes",
  pipeline: "A pipeline build asked for changes",
};

/** runTriggerText names the trigger of a run. A follow-up that no person asked shows its own name. */
export function runTriggerText(trigger: string): string {
  return trigger === "follow_up" ? "Automatic follow-up" : trigger;
}

/** causeText names the cause of a run on a pull request. A run with no follow-up opened the pull request. An unknown cause shows as it is. */
export function causeText(followUp?: { cause: string }): string {
  if (!followUp) return "Opened the pull request";
  return CAUSE_LABELS[followUp.cause] ?? followUp.cause;
}

/** followUpBlockReason names why a button that starts a follow-up is disabled, or answers null when it is enabled. */
export function followUpBlockReason(task: AgentTask, state: AgentTaskPullRequestState): string | null {
  if (!task.acceptance.accepted) return "The task is not accepted.";
  if (task.spec.enabled === false) return "The task is disabled.";
  if (!task.spec.outputs.pullRequest) return "The task opens no pull request.";
  if (state.activeRun) return `The run ${state.activeRun.slice(0, 8)} works on this pull request.`;
  return null;
}

/** refusalText answers the rule that the server named, or the fallback. */
export function refusalText(err: unknown, fallback: string): string {
  return (err instanceof ApiError && err.serverMessage) || fallback;
}
