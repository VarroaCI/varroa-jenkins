// Test factories for the agent task shapes.
import type { AgentTask, AgentTaskPullRequestState, AgentTaskRun } from "../types/agentTask";
import type { RunAgentTask } from "../types";
import type { AssistantApproval, AssistantSession } from "../types/assistant";
import { createAssistantApproval, createAssistantSession } from "./assistantFactories";

export const TASK_RUN_ID = "00000000-0000-7000-8000-0000000000b1";

export function createAgentTask(overrides: Partial<AgentTask> = {}): AgentTask {
  return {
    namespace: "agents-a",
    name: "dependency-update",
    tenant: "tenant-a",
    principal: "agent:tenants/tenant-a/tasks/dependency-update",
    spec: {
      tenantRef: { name: "tenant-a" },
      image: "registry.example/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
      command: ["/usr/local/bin/update"],
      triggers: [{ type: "manual" }, { type: "cron", schedule: "0 3 * * *", timeZone: "UTC" }],
      outputs: { notes: true, pullRequest: {} },
      unattended: ["pull_request"],
    },
    status: {
      conditions: [
        { type: "Accepted", status: "True", reason: "Accepted", lastTransitionTime: "2026-12-20T10:00:00Z" },
      ],
      lastRun: { id: TASK_RUN_ID, trigger: "manual", state: "completed", at: "2026-12-20T10:00:00Z" },
    },
    specHash: "hash-1",
    acceptance: { accepted: true, reason: "", message: "" },
    unattended: { requested: ["pull_request"], granted: [], reason: "NotGranted" },
    ...overrides,
  };
}

export function createAgentTaskRun(overrides: Partial<AgentTaskRun> = {}): AgentTaskRun {
  return {
    id: TASK_RUN_ID,
    requestId: null,
    trigger: "manual",
    state: "completed",
    skipReason: null,
    waitReason: null,
    errorCode: null,
    exitCode: 0,
    startedAt: "2026-12-20T10:00:00Z",
    reportedAt: "2026-12-20T10:05:00Z",
    endedAt: "2026-12-20T10:05:00Z",
    ...overrides,
  };
}

/** TASK_PR_NUMBER is the number of the pull request that the factories of a follow-up name. */
export const TASK_PR_NUMBER = 58;

export function createPullRequestState(overrides: Partial<AgentTaskPullRequestState> = {}): AgentTaskPullRequestState {
  return {
    number: TASK_PR_NUMBER,
    url: "https://git.example/acme/api/pulls/58",
    branch: "varroa/dependency-update/4d2a6c8e0f17",
    base: "main",
    rounds: 0,
    maxRounds: 3,
    waitsForPerson: false,
    ...overrides,
  };
}

export function createTaskSession(overrides: Partial<AssistantSession> = {}): AssistantSession {
  return createAssistantSession({
    id: TASK_RUN_ID,
    kind: "agent_task",
    principal: "agent:tenants/tenant-a/tasks/dependency-update",
    tenant: "tenant-a",
    context: { route: "agent_task" },
    keySource: "tenant",
    state: "completed",
    ...overrides,
  });
}

export function createTaskApproval(overrides: Partial<AssistantApproval> = {}): AssistantApproval {
  return createAssistantApproval({
    sessionId: TASK_RUN_ID,
    tool: "open_pull_request",
    targetKind: "none",
    targetRef: "",
    arguments: {
      repo: "https://git.example/acme/api.git",
      base: "",
      branch: "varroa/dependency-update/1",
      title: "Update the dependencies",
      body: "Two updates.\nNo other change.",
      sha256: "ab".repeat(32),
      head: "c".repeat(40),
      commits: [{ sha: "c".repeat(40), subject: "Update left-pad" }],
      files: ["package.json", "package-lock.json"],
      insertions: 12,
      deletions: 3,
    },
    ...overrides,
  });
}

/** createRunTask is the full entry of a waited task run in a build. The reader may read the tenant of the task. */
export function createRunTask(overrides: Partial<RunAgentTask> = {}): RunAgentTask {
  return {
    ...createShortRunTask(),
    taskTenant: "tenant-a",
    startMode: "waited",
    waited: true,
    runId: TASK_RUN_ID,
    url: `https://varroa.example/pipelines/tenant-a/tasks/dependency-update?run=${TASK_RUN_ID}`,
    startedAt: "2026-12-20T10:00:00Z",
    ...overrides,
  };
}

/** createShortRunTask is the entry of a reader who may not read the tenant of the task. */
export function createShortRunTask(overrides: Partial<RunAgentTask> = {}): RunAgentTask {
  return { stepId: "step-1", attempt: 1, stageId: "2", task: "dependency-update", state: "running", ...overrides };
}

/** createFollowUpApproval covers a push of two commits to the pull request of the task. */
export function createFollowUpApproval(overrides: Partial<AssistantApproval> = {}): AssistantApproval {
  return createTaskApproval({
    tool: "update_pull_request",
    arguments: {
      repo: "https://git.example/acme/api.git",
      branch: "varroa/dependency-update/1",
      pullRequestNumber: 41,
      pullRequestUrl: "https://git.example/acme/api/pulls/41",
      commits: [{ sha: "a".repeat(40), subject: "Merge main" }, { sha: "b".repeat(40), subject: "Fix the lock file" }],
      files: ["package.json", "package-lock.json"],
      conflicts: ["package-lock.json"],
      insertions: 4,
      deletions: 2,
    },
    ...overrides,
  });
}
