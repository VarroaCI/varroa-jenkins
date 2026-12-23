// AgentsTasksTab lists every agent task with its unattended grant. The grant
// control shows to a holder of agenttasks:unattended. A grant opens a review of
// the spec first, and it sends the specHash of the reviewed row. A task that
// changes during the review then answers 409, so no unread spec gets a grant.
import { useEffect, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { listAllAgentTasks, putAgentTaskUnattended } from "../api/client";
import { ApiError } from "../hooks/useApi";
import { canDoGlobal, usePermissions } from "../hooks/usePermissions";
import { Button } from "../components/Button";
import { Card } from "../components/Card";
import type { AgentTask } from "../types/agentTask";
import { GRANT_LABELS, refusalText, taskHref } from "./pipelines/agentTaskText";
import { TaskSpecFacts } from "./pipelines/TaskSpecFacts";
import styles from "./Agents.module.css";

/** wantsGrant answers true for a task that requests more than its grant holds. */
function wantsGrant(t: AgentTask): boolean {
  return t.unattended.requested.length > 0 && t.unattended.reason !== "Granted";
}

/** canGrant answers false for a task whose Tenant is gone. The server refuses that grant. */
function canGrant(t: AgentTask): boolean {
  return wantsGrant(t) && t.acceptance.reason !== "TenantDeleted";
}

/** canRevoke answers true while a grant is stored. The grant of a changed task has no effect, but it has effect again when the change is undone. */
function canRevoke(t: AgentTask): boolean {
  return t.unattended.granted.length > 0 || t.unattended.reason === "SpecChanged";
}

/** hasPage answers false for a task that the Tenant routes do not show, because the Tenant does not own it. */
function hasPage(t: AgentTask): boolean {
  return t.acceptance.reason !== "TenantDeleted" && t.acceptance.reason !== "NamespaceNotOwned";
}

/** AgentsTasksTab renders the agent tasks of every tenant. */
export function AgentsTasksTab() {
  const queryClient = useQueryClient();
  const canToggle = canDoGlobal(usePermissions().data, "agenttasks", "unattended");
  const [review, setReview] = useState<AgentTask | null>(null);
  const [busy, setBusy] = useState(false);
  const [refusal, setRefusal] = useState<string | null>(null);
  const reviewRef = useRef<HTMLParagraphElement | null>(null);
  // The review opens above the table. Focus goes to its first text, because a browser centers a focused element.
  useEffect(() => {
    if (review) reviewRef.current?.focus();
  }, [review]);
  const list = useQuery({ queryKey: ["agent-tasks-all"], queryFn: listAllAgentTasks });
  const items = list.data?.items ?? [];
  const rows = [...items.filter(wantsGrant), ...items.filter((t) => !wantsGrant(t))];

  const write = async (t: AgentTask, tools: string[]) => {
    setBusy(true);
    setRefusal(null);
    try {
      await putAgentTaskUnattended(t.namespace, t.name, { tools, specHash: t.specHash });
    } catch (err) {
      setRefusal(err instanceof ApiError && err.status === 409
        ? "The task changed. Read it again."
        : refusalText(err, "The grant was refused."));
    }
    setReview(null);
    setBusy(false);
    await queryClient.invalidateQueries({ queryKey: ["agent-tasks-all"] });
  };

  const revoke = (t: AgentTask) => {
    if (window.confirm(`Revoke unattended writes for ${t.namespace}/${t.name}?`)) void write(t, []);
  };

  return (
    <div className={styles.stack}>
      {refusal && <p role="alert">{refusal}</p>}
      {review && (
        <Card title={`Grant for ${review.namespace}/${review.name}`}>
          <div role="alertdialog" aria-label="Review the grant" className={styles.stack}>
            <p ref={reviewRef} tabIndex={-1}>
              A run of this task then does these writes without approval: {review.unattended.requested.join(", ")}. The grant
              has no effect after a change of a field below, except Enabled and Limits. A run for a pull request from a fork
              holds no granted write and opens no pull request.
            </p>
            <TaskSpecFacts spec={review.spec} />
            <div className={styles.actions}>
              <Button variant="primary" disabled={busy} onClick={() => void write(review, review.unattended.requested)}>
                Confirm grant
              </Button>
              <Button variant="ghost" onClick={() => setReview(null)}>Cancel</Button>
            </div>
          </div>
        </Card>
      )}
      <Card title="All agent tasks">
        {list.isPending && <p>Loading agent tasks…</p>}
        {list.error && !list.data && <p role="alert">The agent tasks could not be read.</p>}
        {list.data && rows.length === 0 && <p>No agent tasks yet.</p>}
        {rows.length > 0 && (
          <div className={styles.tableScroll}>
            <table className={styles.table}>
              <thead>
                <tr>
                  <th scope="col">Name</th>
                  <th scope="col">Unattended</th>
                  <th scope="col">Requested writes</th>
                  <th scope="col">Tenant</th>
                  <th scope="col">Accepted</th>
                </tr>
              </thead>
              <tbody>
                {rows.map((t) => (
                  <tr key={`${t.namespace}/${t.name}`}>
                    <td>{hasPage(t) ? <Link to={taskHref(t)}>{t.namespace}/{t.name}</Link> : `${t.namespace}/${t.name}`}</td>
                    <td>
                      {GRANT_LABELS[t.unattended.reason] ?? t.unattended.reason}
                      {t.unattended.granted.length > 0 && `: ${t.unattended.granted.join(", ")}`}
                      {canToggle && (
                        <div className={styles.actions}>
                          {canGrant(t) && <Button size="sm" onClick={() => { setRefusal(null); setReview(t); }}>Grant</Button>}
                          {canRevoke(t) && <Button size="sm" disabled={busy} onClick={() => revoke(t)}>Revoke</Button>}
                        </div>
                      )}
                    </td>
                    <td>{t.unattended.requested.join(", ") || "None"}</td>
                    <td>{t.tenant}</td>
                    <td>{t.acceptance.accepted ? "Yes" : `No: ${t.acceptance.reason}`}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Card>
    </div>
  );
}
