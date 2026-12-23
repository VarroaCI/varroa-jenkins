// TenantTasksCard shows the agent tasks of a pipelines Tenant on its home page:
// how many it holds, the ones that need a person, and the next start. The card
// renders nothing, and reads nothing, with the feature off. It also renders
// nothing when the Tenant holds no task, and when the server answers 403 or 404,
// because the reader may not read the tasks. Each other failed read shows one
// sentence, because the card holds the only link to the task list.
import { Link } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { listAgentTasks } from "../../api/client";
import { useFeatures } from "../../context/FeaturesContext";
import { ApiError } from "../../hooks/useApi";
import { Card } from "../../components/Card";
import { taskHref, tasksHref, waitsForApproval } from "./agentTaskText";
import { TASKS_REFRESH_MS } from "./TenantTasksPage";
import styles from "./TenantTasksCard.module.css";

/** TenantTasksCard renders the task summary of one tenant. */
export default function TenantTasksCard({ tenant }: { tenant: string }) {
  const on = useFeatures().agentTasks;
  const list = useQuery({
    queryKey: ["agent-tasks", tenant],
    queryFn: () => listAgentTasks(tenant),
    enabled: on,
    refetchInterval: TASKS_REFRESH_MS,
  });
  if (!on) return null;
  const headerRight = <Link to={tasksHref(tenant)}>Open</Link>;
  if (list.error && !list.data) {
    if (list.error instanceof ApiError && (list.error.status === 403 || list.error.status === 404)) return null;
    return (
      <div className={styles.card}>
        <Card title="Agent tasks" headerRight={headerRight}>
          <p role="alert">The tasks could not be read.</p>
        </Card>
      </div>
    );
  }
  const tasks = list.data?.items ?? [];
  if ( tasks.length === 0) return null;
  const waiting = tasks.filter(waitsForApproval);
  const refused = tasks.filter((t) => !t.acceptance.accepted);
  const next = tasks.map((t) => t.status.nextFire).filter((at) => at !== undefined).sort((a, b) => Date.parse(a) - Date.parse(b))[0];
  return (
    <div className={styles.card}>
      <Card title="Agent tasks" headerRight={headerRight}>
        <dl className={styles.facts}>
          {waiting.length > 0 && (
            <>
              <dt>Waiting for approval</dt>
              <dd>
                {waiting.map((t) => (
                  <div key={`${t.namespace}/${t.name}`}>{t.name} · <Link to={taskHref(t, { tab: "approvals" })}>Review</Link></div>
                ))}
              </dd>
            </>
          )}
          {refused.length > 0 && (
            <>
              <dt>Not accepted</dt>
              <dd>
                {refused.map((t) => (
                  <div key={`${t.namespace}/${t.name}`}><Link to={taskHref(t)}>{t.name}</Link> · {t.acceptance.reason}</div>
                ))}
              </dd>
            </>
          )}
          <dt>Tasks</dt>
          <dd>{tasks.length}</dd>
          <dt>Next start</dt>
          <dd>{next ? new Date(next).toLocaleString() : "None"}</dd>
        </dl>
      </Card>
    </div>
  );
}
