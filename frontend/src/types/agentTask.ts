// Types of the agent task routes. An agent task is an AgentTask object that runs
// a command of a tenant image in a sandbox for one pipelines Tenant. The BFF
// writes these shapes; api/openapi/components/schemas.yaml is the contract.
import type { AssistantSessionState, AssistantSkipReason, DataSharingLevel, StartedBy, StreamErrorCode, TaskActor } from "./assistant";

/** One condition of an AgentTask. */
export interface AgentTaskCondition {
  type: string;
  status: "True" | "False" | "Unknown";
  reason: string;
  message?: string;
  lastTransitionTime: string;
  observedGeneration?: number;
}

/** One trigger of an AgentTask. */
export interface AgentTaskTrigger {
  type: "manual" | "cron" | "webhook" | "forge" | "platform" | "pipeline";
  schedule?: string;
  timeZone?: string;
  events?: string[];
  repository?: string;
  debounce?: string;
  /** The jobs that a pipeline trigger allows. An empty or absent list allows each job of the tenant. */
  jobs?: string[];
}

/** One host that a run can reach. It names a Secret key and never holds a value. */
export interface AgentTaskReach {
  host: string;
  port?: number;
  scheme?: "https" | "http";
  passthrough?: boolean;
  env?: string;
  allowForks?: boolean;
  /** Exactly one of secretRef and engineCredential is present. */
  credential?: { secretRef?: { name: string; key: string }; engineCredential?: string; header?: string; prefix?: string };
}

/** The spec of an AgentTask. */
export interface AgentTaskSpec {
  tenantRef: { name: string };
  /** Absent means enabled. */
  enabled?: boolean;
  image: string;
  command: string[];
  env?: { name: string; value?: string }[];
  goal?: string;
  model?: string;
  dataSharing?: DataSharingLevel;
  triggers?: AgentTaskTrigger[];
  workspace?: { repository: string; ref?: string };
  reach?: AgentTaskReach[];
  outputs: {
    notes?: boolean;
    issues?: { repo: string; forge: string; labels?: string[] };
    webhook?: boolean;
    review?: boolean;
    pullRequest?: { base?: string; followUps?: { causes: AgentTaskCause[] } };
  };
  limits?: {
    timeout?: string;
    cpu?: string;
    memory?: string;
    concurrency?: number;
    runsPerDay?: number;
    concurrencyPolicy?: "Skip" | "Replace";
  };
  unattended?: string[];
}

/** Why a task is not accepted. It is empty for an accepted task. */
export type AgentTaskAcceptanceReason = "" | "TenantDeleted" | "NamespaceNotOwned" | "NameConflict" | "OverLimit";

/** The state of the unattended grant of a task. */
export type AgentTaskGrantReason = "NotRequested" | "NotGranted" | "SpecChanged" | "PartiallyGranted" | "Granted";

/** The requested unattended writes and the ones that have effect. */
export interface AgentTaskUnattended {
  requested: string[];
  granted: string[];
  reason: AgentTaskGrantReason;
}

/** One agent task. */
export interface AgentTask {
  namespace: string;
  name: string;
  tenant: string;
  principal: string;
  spec: AgentTaskSpec;
  status: {
    conditions?: AgentTaskCondition[];
    lastRun?: { id: string; trigger: string; state: string; at: string };
    nextFire?: string;
    boundTenant?: { name: string; uid: string };
    observedGeneration?: number;
  };
  /** The hash that a grant of unattended writes names. */
  specHash: string;
  acceptance: { accepted: boolean; reason: AgentTaskAcceptanceReason; message: string };
  unattended: AgentTaskUnattended;
}

export interface AgentTaskList {
  items: AgentTask[];
}

/** One run of an agent task. The id is the id of its session. */
export interface AgentTaskRun {
  id: string;
  requestId: string | null;
  trigger: string;
  state: AssistantSessionState;
  skipReason: AssistantSkipReason | null;
  /** no_worker while a running run waits for a free sandbox worker. */
  waitReason: "no_worker" | null;
  errorCode: StreamErrorCode | null;
  exitCode: number | null;
  startedAt: string;
  reportedAt: string | null;
  endedAt: string | null;
  /** The usage file as the image wrote it. Varroa does not check it. */
  usage?: unknown;
  pullRequestUrl?: string;
  /** The number of the pull request of the run. Absent without one. */
  pullRequestNumber?: number;
  /** The cause of a run that changes an open pull request. Absent for each other run. */
  followUp?: { cause: string; round?: number; head?: string };
  /** The build that started the run. Absent for each other run. */
  startedBy?: StartedBy;
  cancelledBy?: TaskActor;
}

export interface AgentTaskRunList {
  items: AgentTaskRun[];
  /** Empty on the last page. */
  nextCursor: string;
}

/** What Varroa knows now about the pull request of a run. */
export interface AgentTaskPullRequestState {
  number: number;
  url: string;
  branch: string;
  base: string;
  /** The run that works on the pull request. No other run can start. */
  activeRun?: string;
  /** The runs with no person since the last request of a person. */
  rounds: number;
  /** The most runs with no person that start one after another. */
  maxRounds: number;
  /** True after an event came and all rounds were used. */
  waitsForPerson: boolean;
}

/** The events that start a run for an open pull request with no person. */
export type AgentTaskCause = "build_failed" | "changes_requested" | "conflict" | "pipeline";

/** One run with the state of its pull request. The page reads no other field of the detail. */
export interface AgentTaskRunDetail extends AgentTaskRun {
  pullRequest?: AgentTaskPullRequestState;
}

export interface AgentTaskRunInput {
  inputs?: Record<string, unknown>;
  probe?: boolean;
  /** The number of a pull request that the task opened. The run adds commits to it. */
  pullRequest?: number;
  /** Merges the present target branch into the pull request. It needs pullRequest. */
  update?: boolean;
}

/** The answer of a start. The run holds the same requestId in the run list. */
export interface AgentTaskRunRequest {
  requestId: string;
}

/** The complete list of granted tools. An empty list removes the grant. */
export interface AgentTaskGrantRequest {
  tools: string[];
  specHash: string;
}

export interface AgentTaskGrantResult {
  namespace: string;
  name: string;
  unattended: AgentTaskUnattended;
}
