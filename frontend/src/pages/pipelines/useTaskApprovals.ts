import { useQueries, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { listAssistantApprovals } from "../../api/client";
import type { RunAgentTask } from "../../types";
import type { AssistantApproval, AssistantApprovalList } from "../../types/assistant";
import { RUN_REFRESH_MS } from "./agentTaskRuns";
import { isShortEntry } from "./runTasks";

const KEY = "build-task-approvals";

/** One waiting approval with the entry of its task run. */
export interface TaskApproval {
  entry: RunAgentTask;
  approval: AssistantApproval;
}

/**
 * useTaskApprovals reads the pending approvals of the entries that wait for one.
 * It answers them in the order of their request time. A short entry gets no
 * read. A refused read answers nothing, also nothing of an earlier read.
 */
export function useTaskApprovals(entries: readonly RunAgentTask[]): TaskApproval[] {
  const waiting = entries.filter((e) => e.state === "waiting_approval" && !isShortEntry(e));
  const reads = useQueries({
    queries: waiting.map((e) => ({
      queryKey: [KEY, e.runId],
      queryFn: () => listAssistantApprovals({ session: e.runId, state: "pending" }),
      refetchInterval: 3 * RUN_REFRESH_MS,
      retry: false,
      staleTime: 0,
      // An entry that waits again must not show the approval of its earlier wait.
      gcTime: 0,
    })),
  });
  return waiting
    .flatMap((entry, i) => {
      const items = reads[i].isError ? [] : (reads[i].data?.items ?? []);
      return items.filter((a) => a.state === "pending").map((approval) => ({ entry, approval }));
    })
    .sort(({ approval: a }, { approval: b }) => Date.parse(a.requestedAt) - Date.parse(b.requestedAt) || (a.id < b.id ? -1 : 1));
}

/** useReadTaskApprovals answers a function that reads each shown approval again. */
export function useReadTaskApprovals(): () => Promise<void> {
  const client = useQueryClient();
  return () => client.invalidateQueries({ queryKey: [KEY] });
}

/** showsApproval answers true while the last read of useTaskApprovals still holds the approval. */
export function showsApproval(client: QueryClient, approval: AssistantApproval): boolean {
  const read = client.getQueryState<AssistantApprovalList>([KEY, approval.sessionId]);
  return read?.status === "success" && !!read.data?.items.some((a) => a.id === approval.id && a.state === "pending");
}
