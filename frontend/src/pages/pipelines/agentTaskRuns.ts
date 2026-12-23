// The reads of the runs of an agent task. The run list has no state filter and
// no read of one run, so a reader that needs certain runs walks the pages. Each
// walk ends after RUN_WALK_PAGES pages.
import { listAgentTaskRuns } from "../../api/client";
import type { AgentTask, AgentTaskRun } from "../../types/agentTask";

/** RUN_WALK_LIMIT is the largest page that the server answers. */
const RUN_WALK_LIMIT = 200;
/** RUN_WALK_PAGES bounds a walk of the run list. */
export const RUN_WALK_PAGES = 5;
/** RUN_REFRESH_MS is the interval of a run read while a run has not ended. */
export const RUN_REFRESH_MS = 5000;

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

/** taskRunKeys are the query keys of the runs of one task. A change of a run refreshes all of them. */
export const taskRunKeys = {
  all: (t: AgentTask) => ["agent-task-runs", t.tenant, t.namespace, t.name] as const,
  list: (t: AgentTask) => [...taskRunKeys.all(t), "list"] as const,
  run: (t: AgentTask, id: string) => [...taskRunKeys.all(t), "run", id] as const,
  approvals: (t: AgentTask) => [...taskRunKeys.all(t), "approvals"] as const,
};
