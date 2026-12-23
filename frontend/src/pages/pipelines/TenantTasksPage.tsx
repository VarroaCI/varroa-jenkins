// TenantTasksPage lists the agent tasks of one pipelines Tenant. A task that
// needs a person shows first: a task that is not accepted, and a task whose
// newest run waits for approval. The page needs the tenant read check.
import { Link, useParams } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { listAgentTasks } from "../../api/client";
import { ApiError, isRecordStoreUnreachable } from "../../hooks/useApi";
import { useDocumentTitle } from "../../hooks/useDocumentTitle";
import { Card } from "../../components/Card";
import { NotFoundPage, RecordStoreDisabledPage, RecordStoreUnreachablePage } from "../../components/RecoveryState";
import { age } from "../../components/activityTimeline.util";
import { labelFor } from "../../components/assistant/labels";
import type { AgentTask } from "../../types/agentTask";
import { needsPerson, taskHref, triggerText, waitsForApproval } from "./agentTaskText";
import styles from "./TenantTaskPage.module.css";

/** TASKS_REFRESH_MS is the interval of the list read. The status of a task lags its run by some seconds. */
export const TASKS_REFRESH_MS = 30_000;

/** TenantTasksPage renders the task list of one tenant. */
export default function TenantTasksPage() {
  const { tenant = "" } = useParams();
  useDocumentTitle(`${tenant} · Agent tasks`);
  const list = useQuery({
    queryKey: ["agent-tasks", tenant],
    queryFn: () => listAgentTasks(tenant),
    refetchInterval: TASKS_REFRESH_MS,
    retry: (count, err) => !(err instanceof ApiError && err.status === 404) && count < 2,
  });
  if (list.error instanceof ApiError && list.error.status === 404) return <NotFoundPage />;
  if (!list.data && isRecordStoreUnreachable(list.error)) return <RecordStoreUnreachablePage onRetry={() => void list.refetch()} />;
  if (!list.data && list.error instanceof ApiError && list.error.status === 503) return <RecordStoreDisabledPage />;

  const items = list.data?.items ?? [];
  const rows = [...items.filter(needsPerson), ...items.filter((t) => !needsPerson(t))];
  return (
    <div className={styles.page}>
      <nav className={styles.crumbs}>
        <Link to={`/pipelines/${encodeURIComponent(tenant)}`}>{tenant}</Link>
      </nav>
      <h1 className={styles.title}>Agent tasks · {tenant}</h1>
      <Card title="Tasks">
        {list.isPending && <p>Loading tasks…</p>}
        {list.error && !list.data && <p role="alert">The tasks could not be read.</p>}
        {list.data && rows.length === 0 && <p>No agent tasks yet.</p>}
        {rows.length > 0 && (
          <div className={styles.tableScroll}>
            <table className={styles.table}>
              <thead>
                <tr>
                  <th scope="col">Name</th>
                  <th scope="col">Last run</th>
                  <th scope="col">Accepted</th>
                  <th scope="col">Enabled</th>
                  <th scope="col">Triggers</th>
                  <th scope="col">Next start</th>
                </tr>
              </thead>
              <tbody>
                {rows.map((t) => <TaskRow key={`${t.namespace}/${t.name}`} task={t} />)}
              </tbody>
            </table>
          </div>
        )}
      </Card>
    </div>
  );
}

function TaskRow({ task }: { task: AgentTask }) {
  const last = task.status.lastRun;
  return (
    <tr>
      <td>
        <Link to={taskHref(task)}>{task.name}</Link>
        <div className={styles.meta}>{task.namespace}</div>
      </td>
      <td>
        {last ? (
          <Link className={waitsForApproval(task) ? styles.attention : undefined} to={taskHref(task, { run: last.id })}>
            {labelFor("sessionStates", last.state)} · {age(last.at)}
          </Link>
        ) : "None yet"}
        {waitsForApproval(task) && <div><Link to={taskHref(task, { tab: "approvals" })}>Review</Link></div>}
      </td>
      <td>
        {task.acceptance.accepted ? "Yes" : (
          <>
            <span className={styles.attention}>No: {task.acceptance.reason}</span>
            <div className={styles.meta}>{task.acceptance.message}</div>
          </>
        )}
      </td>
      <td>{task.spec.enabled === false ? "No" : "Yes"}</td>
      <td>{(task.spec.triggers ?? []).map((t, i) => <div key={i}>{triggerText(t)}</div>)}</td>
      <td>{task.status.nextFire ? new Date(task.status.nextFire).toLocaleString() : "None"}</td>
    </tr>
  );
}
