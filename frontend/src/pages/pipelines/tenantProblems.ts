// The problems of a tenant, for the card Needs attention and for the marks of the
// tabs. It imports no React, so each rule has a test with no render.
import type { AgentTask } from "../../types/agentTask";
import type { FleetLock, RunnerEntry, TenantCell, TenantSecretUse, TenantSecretsView } from "../../types";
import { age } from "../../components/activityTimeline.util";
import { holderOf } from "../../lib/fleetLocks";
import { waitsForApproval } from "./agentTaskText";
import { relativeJob } from "./pageTitles";
import { BAD_REFERENCE_TEXT, ENGINE_LABELS, engineHasProblem, engineText, groupSecrets, isRefused } from "./tenantSecrets";

/** The tabs of the tenant home, as the address holds them in "tab". */
export type HomeTab = "pipelines" | "tasks" | "secrets" | "locks" | "runners";

export interface TenantProblem {
  key: string;
  /** The tab that holds the detail. A problem of the placement has none. */
  tab?: HomeTab;
  tone: "bad" | "warn";
  badge: string;
  /** The name of the thing with the problem. */
  subject?: string;
  text: string;
  /** Where and when. */
  detail?: string;
}

/**
 * LOCK_WAIT_MS is the wait after which a lock is a problem. Runs that take turns on
 * a lock wait for a short time, and that is the purpose of a lock.
 */
export const LOCK_WAIT_MS = 5 * 60_000;

/** eventPlace names the job and the build of a use, such as "web/main #42". It is empty for a read of no job. */
export function eventPlace(use: TenantSecretUse, tenantFolder: string, job?: string): string {
  const path = use.jobPath && use.jobPath !== job ? relativeJob(tenantFolder, use.jobPath) : "";
  return [path, use.buildNumber ? `#${use.buildNumber}` : ""].filter(Boolean).join(" ");
}

export function placementProblems(cell: TenantCell | undefined): TenantProblem[] {
  if (cell?.state !== "unplaced") return [];
  const text = cell.reason
    ? `This tenant has no cell. Reason: ${cell.reason}. Ask an operator to act on it.`
    : "This tenant has no cell. Ask an operator to check its placement.";
  return [{ key: "placement", tone: "warn", badge: "Not placed", text }];
}

export function secretProblems(view: TenantSecretsView | undefined, tenantFolder: string): TenantProblem[] {
  if (!view) return [];
  const engine: TenantProblem[] = view.engine !== "ready" && engineHasProblem(view.engine)
    ? [{ key: "engine", tab: "secrets", tone: "warn", badge: ENGINE_LABELS[view.engine], text: engineText(view) }]
    : [];
  return engine.concat(
    groupSecrets(view).problems.map((c): TenantProblem => {
      if (c.lastRefusal && isRefused(c)) {
        const place = eventPlace(c.lastRefusal, tenantFolder);
        return {
          key: `secret/${c.id}`, tab: "secrets", tone: "bad", badge: "Refused", subject: c.id, text: c.lastRefusal.text,
          detail: [place, age(c.lastRefusal.at)].filter(Boolean).join(" · "),
        };
      }
      return { key: `secret/${c.id}`, tab: "secrets", tone: "warn", badge: "Reference not valid", subject: c.id, text: BAD_REFERENCE_TEXT };
    }),
  );
}

export function taskProblems(tasks: AgentTask[]): TenantProblem[] {
  const approvals = tasks.filter(waitsForApproval).map((t): TenantProblem => ({
    key: `task/${t.namespace}/${t.name}`, tab: "tasks", tone: "warn", badge: "Waits for approval", subject: t.name,
    text: "A run of this task waits for a person.",
    detail: t.status.lastRun ? age(t.status.lastRun.at) : undefined,
  }));
  const refused = tasks.filter((t) => !t.acceptance.accepted && !waitsForApproval(t)).map((t): TenantProblem => ({
    key: `task/${t.namespace}/${t.name}`, tab: "tasks", tone: "bad", badge: "Not accepted", subject: t.name,
    text: `Varroa does not accept this task. Reason: ${t.acceptance.reason}.`,
  }));
  return approvals.concat(refused);
}

export function lockProblems(items: FleetLock[], tenantFolder: string, now: number): TenantProblem[] {
  return items
    .filter((row) => row.state === "waiting" && !!row.waitingSince && now - Date.parse(row.waitingSince) >= LOCK_WAIT_MS)
    .map((row): TenantProblem => {
      const holder = holderOf(items, row);
      return {
        key: `lock/${row.name}/${row.runId}`, tab: "locks", tone: "warn", badge: "Waits for a lock",
        subject: relativeJob(tenantFolder, row.jobPath),
        text: `A run waits for ${row.name}.${holder ? ` A run of ${relativeJob(tenantFolder, holder.jobPath)} holds it.` : ""}`,
        detail: row.waitingSince ? age(row.waitingSince) : undefined,
      };
    });
}

export function runnerProblems(runners: RunnerEntry[]): TenantProblem[] {
  return runners.filter((r) => !r.status.connected).map((r): TenantProblem => ({
    key: `runner/${r.name}`, tab: "runners", tone: "bad", badge: "Not connected", subject: r.name,
    text: "The runner is not connected.",
    detail: r.status.lastSeen ? `last seen ${age(r.status.lastSeen)}` : undefined,
  }));
}
