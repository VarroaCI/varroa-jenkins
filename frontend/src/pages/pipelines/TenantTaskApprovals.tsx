// TenantTaskApprovals lists the runs of one agent task that wait for approval,
// with the change that each one asks for. The arguments are text of a sandbox, so
// each one renders as a text node. Approve and Deny show only to a viewer who
// holds the tenant write check. The server checks every decision again.
import { useState } from "react";
import { Link } from "react-router-dom";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { listAssistantApprovals } from "../../api/client";
import { canAccessTenantPipeline, usePermissions } from "../../hooks/usePermissions";
import { Button } from "../../components/Button";
import { Card } from "../../components/Card";
import { useAssistant } from "../../components/assistant/AssistantProvider";
import { canDenyTask, taskApproveBlockReason } from "../../components/assistant/approvalHint";
import type { AgentTask } from "../../types/agentTask";
import type { AssistantApproval } from "../../types/assistant";
import { taskHref } from "./agentTaskText";
import { RUN_REFRESH_MS, decideTaskApproval, listWaitingRuns, pushingText, taskRunKeys } from "./agentTaskRuns";
import { TaskApprovalFacts } from "./TaskApprovalFacts";
import styles from "./TenantTaskPage.module.css";

/** Notice is the outcome of the last decision. */
interface Notice {
  id: string;
  run: string;
  text: string;
  failed: boolean;
}

/** TenantTaskApprovals renders the waiting approvals of one task. */
export function TenantTaskApprovals({ task }: { task: AgentTask }) {
  const queryClient = useQueryClient();
  const [notice, setNotice] = useState<Notice | null>(null);
  const list = useQuery({
    queryKey: taskRunKeys.approvals(task),
    queryFn: async () => {
      const { runs, complete } = await listWaitingRuns(task);
      const pages = await Promise.all(runs.map((r) => listAssistantApprovals({ session: r.id, state: "pending" })));
      return { complete, items: pages.flatMap((p) => p.items).filter((a) => a.state === "pending") };
    },
    refetchInterval: 3 * RUN_REFRESH_MS,
  });
  const items = list.data?.items ?? [];

  const refresh = async () => {
    await queryClient.invalidateQueries({ queryKey: taskRunKeys.all(task) });
    void queryClient.invalidateQueries({ queryKey: ["agent-task", task.tenant, task.name] });
    void queryClient.invalidateQueries({ queryKey: ["agent-tasks", task.tenant] });
  };

  const decide = async (a: AssistantApproval, reason: string | null) => {
    setNotice(null);
    setNotice({ id: a.id, run: a.sessionId, ...(await decideTaskApproval(a, reason)) });
    await refresh();
  };

  // A row that still waits shows its own error.
  const rowNotice = notice?.failed && items.some((a) => a.id === notice.id) ? notice : null;
  return (
    <Card title="Approvals">
      <div className={styles.stack}>
        {notice && !rowNotice && (
          <p role={notice.failed ? "alert" : "status"}>
            {notice.text} <Link to={taskHref(task, { run: notice.run })}>Open the run</Link>
          </p>
        )}
        {list.isPending && <p>Loading approvals…</p>}
        {list.error && !list.data && <p role="alert">The approvals could not be read.</p>}
        {list.data && items.length === 0 && <p>No approvals are waiting.</p>}
        {list.data && !list.data.complete && (
          <p className={styles.meta}>The page reads the newest runs only. An older run can also wait for approval.</p>
        )}
        {items.length > 0 && (
          <ul className={styles.list}>
            {items.map((a) => (
              <ApprovalRow
                key={a.id}
                task={task}
                approval={a}
                error={rowNotice?.id === a.id ? rowNotice.text : null}
                onDecide={decide}
              />
            ))}
          </ul>
        )}
      </div>
    </Card>
  );
}

/** ApprovalRow shows one pending pull request and its decision. */
function ApprovalRow({ task, approval, error, onDecide }: {
  task: AgentTask;
  approval: AssistantApproval;
  error: string | null;
  onDecide: (a: AssistantApproval, reason: string | null) => Promise<void>;
}) {
  const perms = usePermissions().data;
  const { paused } = useAssistant();
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState<"approve" | "deny" | null>(null);
  const canWrite = canAccessTenantPipeline(perms, task.tenant, "write");
  const blocked = taskApproveBlockReason(approval, task.tenant, perms, paused);

  const run = async (kind: "approve" | "deny") => {
    setBusy(kind);
    try {
      await onDecide(approval, kind === "approve" ? null : reason);
    } finally {
      setBusy(null);
    }
  };

  return (
    <li className={styles.approval}>
      <TaskApprovalFacts tool={approval.tool} args={approval.arguments} />
      <div className={styles.meta}>
        Expires {new Date(approval.expiresAt).toLocaleString()} · <Link to={taskHref(task, { run: approval.sessionId })}>Open the run</Link>
      </div>
      {canWrite && (
        <>
          <div className={styles.actions}>
            <Button variant="primary" disabled={blocked !== null || busy !== null} onClick={() => void run("approve")}>
              Approve
            </Button>
            <label className={styles.actions}>
              Reason
              <input value={reason} maxLength={500} onChange={(e) => setReason(e.target.value)} />
            </label>
            <Button disabled={!canDenyTask(approval, task.tenant, perms) || busy !== null} onClick={() => void run("deny")}>
              Deny
            </Button>
          </div>
          {error && <p role="alert">{error}</p>}
          {blocked && <p className={styles.meta}>{blocked}</p>}
          {busy === "approve" && <p role="status" className={styles.meta}>{pushingText(approval.tool)}</p>}
        </>
      )}
    </li>
  );
}
