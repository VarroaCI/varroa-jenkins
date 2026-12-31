// TenantTasksCard is the Agent tasks tab of the tenant home: how many tasks the
// Tenant holds, the ones that need a person, and the next start. useTenantTasks
// decides if the page shows the tab. With the feature off it sends no request, and
// a 403 or a 404 hides the tab, because the reader may not read the tasks.
import { Link } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { listAgentTasks } from "../../api/client";
import { useFeatures } from "../../context/FeaturesContext";
import { ApiError } from "../../hooks/useApi";
import { SectionCard } from "./SectionCard";
import { taskHref, tasksHref, waitsForApproval } from "./agentTaskText";
import { TASKS_REFRESH_MS } from "./TenantTasksPage";
import styles from "./TenantTasksCard.module.css";

/** isRefusal answers true for a 403 and a 404: the reader may not read the tasks. */
function isRefusal(error: unknown): boolean {
  return error instanceof ApiError && (error.status === 403 || error.status === 404);
}

/**
 * useTenantTasks reads the agent tasks of a tenant. on answers if the page shows the
 * tab. A refusal is the data null, so the tab stays hidden until a read succeeds, also
 * while a new request is pending. The key differs from the key of the task page, which
 * needs the error. A refusal stops the poll. Each other failed read gives no items.
 */
export function useTenantTasks(tenant: string) {
  const feature = useFeatures().agentTasks;
  const list = useQuery({
    queryKey: ["agent-tasks", tenant, "home"],
    queryFn: () => listAgentTasks(tenant).catch((error: unknown) => {
      if (isRefusal(error)) return null;
      throw error;
    }),
    enabled: feature,
    refetchInterval: (query) => (query.state.data === null ? false : TASKS_REFRESH_MS),
  });
  const on = feature && list.data !== null;
  const failed = !!list.error;
  return { on, items: on && !failed ? list.data?.items : undefined, failed };
}

/** TenantTasksCard renders the task summary of one tenant. */
export default function TenantTasksCard({ tenant }: { tenant: string }) {
  const { on, items: tasks, failed } = useTenantTasks(tenant);
  if (!on) return null;
  const headerRight = <Link to={tasksHref(tenant)}>Open</Link>;
  if (failed || !tasks || tasks.length === 0) {
    return (
      <div className={styles.card}>
        <SectionCard title="Agent tasks" headerRight={headerRight}>
          {failed ? (
            <p role="alert">The tasks could not be read.</p>
          ) : (
            <p className={styles.dim}>{tasks ? "No agent tasks yet." : "Loading agent tasks…"}</p>
          )}
        </SectionCard>
      </div>
    );
  }
  const waiting = tasks.filter(waitsForApproval);
  const refused = tasks.filter((t) => !t.acceptance.accepted);
  const next = tasks.map((t) => t.status.nextFire).filter((at) => at !== undefined).sort((a, b) => Date.parse(a) - Date.parse(b))[0];
  return (
    <div className={styles.card}>
      <SectionCard title="Agent tasks" headerRight={headerRight}>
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
      </SectionCard>
    </div>
  );
}
