// TenantTaskPage shows one agent task: its runs, its approvals, and its spec.
// The query ?namespace= names the task, because two namespaces can hold one task
// name. The query ?run= opens the page of one run. The page needs the tenant read
// check, and it holds no form that edits the task.
import { useCallback, useEffect, useRef, useState } from "react";
import { Link, useParams, useSearchParams } from "react-router-dom";
import { useInfiniteQuery, useQuery, useQueryClient } from "@tanstack/react-query";
import { cancelAgentTaskRun, getAgentTask, listAgentTaskRuns } from "../../api/client";
import { ApiError, isRecordStoreUnreachable } from "../../hooks/useApi";
import { canAccessTenantPipeline, usePermissions } from "../../hooks/usePermissions";
import { useDocumentTitle } from "../../hooks/useDocumentTitle";
import { Button } from "../../components/Button";
import { Card } from "../../components/Card";
import { NotFoundPage, RecordStoreDisabledPage, RecordStoreUnreachablePage } from "../../components/RecoveryState";
import { Tabs, tabPanelProps } from "../../components/Tabs";
import { age } from "../../components/activityTimeline.util";
import type { AgentTask, AgentTaskRun } from "../../types/agentTask";
import { isLiveRun, refusalText, runStateText, taskHref, tasksHref, waitsForApproval } from "./agentTaskText";
import { RUN_REFRESH_MS, taskRunKeys } from "./agentTaskRuns";
import { TaskSpecFacts } from "./TaskSpecFacts";
import { TenantTaskApprovals } from "./TenantTaskApprovals";
import { TenantTaskRun } from "./TenantTaskRun";
import { TenantTaskRunDialog } from "./TenantTaskRunDialog";
import styles from "./TenantTaskPage.module.css";

const TABS = [
  { id: "runs", label: "Runs" },
  { id: "approvals", label: "Approvals" },
  { id: "settings", label: "Settings" },
];

/** TASK_REFRESH_MS is the interval of the task read, and of the run list when no run is live. */
const TASK_REFRESH_MS = 30_000;
/** START_WAIT_MS bounds the wait for the run of a start. A start can give no run, for example when the task changes first. */
export const START_WAIT_MS = 60_000;

/** TenantTaskPage renders one agent task, or one run of it. */
export default function TenantTaskPage() {
  const { tenant = "", task: name = "" } = useParams();
  const [params, setParams] = useSearchParams();
  const namespace = params.get("namespace") ?? undefined;
  const runId = params.get("run");
  const tabParam = params.get("tab") ?? "runs";
  const activeTab = TABS.some((t) => t.id === tabParam) ? tabParam : "runs";
  useDocumentTitle(`${tenant} · ${name}`);

  const query = useQuery({
    queryKey: ["agent-task", tenant, name, namespace ?? ""],
    queryFn: () => getAgentTask(tenant, name, namespace),
    refetchInterval: TASK_REFRESH_MS,
    retry: (count, err) => !(err instanceof ApiError && err.status === 404) && count < 2,
  });

  if (query.error instanceof ApiError && query.error.status === 404) return <NotFoundPage />;
  if (!query.data && isRecordStoreUnreachable(query.error)) return <RecordStoreUnreachablePage onRetry={() => void query.refetch()} />;
  if (!query.data && query.error instanceof ApiError && query.error.status === 503) return <RecordStoreDisabledPage />;
  if (query.isPending) return <div className={styles.page}>Loading the task…</div>;
  if (!query.data) return <div className={styles.page} role="alert">{refusalText(query.error, "The task could not be read.")}</div>;
  const task = query.data;

  const crumbs = (
    <nav className={styles.crumbs}>
      <Link to={tasksHref(tenant)}>Agent tasks</Link>
      {runId && <> / <Link to={taskHref(task)}>{task.name}</Link></>}
    </nav>
  );
  if (runId) {
    return (
      <div className={styles.page}>
        {crumbs}
        <h1 className={styles.title}>Run {runId.slice(0, 8)}</h1>
        <TenantTaskRun key={runId} task={task} runId={runId} />
      </div>
    );
  }

  return (
    <div className={styles.page}>
      {crumbs}
      <h1 className={styles.title}>{task.name} · {tenant}</h1>
      {!task.acceptance.accepted && (
        <div className={styles.notice}>
          <strong>Not accepted: {task.acceptance.reason}</strong>
          <span>{task.acceptance.message}</span>
        </div>
      )}
      {waitsForApproval(task) && activeTab !== "approvals" && (
        <div className={styles.notice}>
          <strong>A run waits for approval.</strong>
          <Link to={taskHref(task, { tab: "approvals" })}>Review</Link>
        </div>
      )}
      <Tabs
        tabs={TABS}
        activeTab={activeTab}
        idBase="agent-task"
        ariaLabel="Agent task sections"
        onSelect={(id) => setParams((p) => {
          const next = new URLSearchParams(p);
          next.set("tab", id);
          return next;
        })}
      />
      <div {...tabPanelProps("agent-task", activeTab)}>
        {activeTab === "runs" && <RunsTab task={task} />}
        {activeTab === "approvals" && <TenantTaskApprovals task={task} />}
        {activeTab === "settings" && <SettingsTab task={task} />}
      </div>
    </div>
  );
}

/** RunsTab lists the runs, newest first. It starts a run, finds that run by its request id, and cancels a run. */
function RunsTab({ task }: { task: AgentTask }) {
  const queryClient = useQueryClient();
  const canWrite = canAccessTenantPipeline(usePermissions().data, task.tenant, "write");
  const [requestId, setRequestId] = useState<string | null>(null);
  const [gaveUp, setGaveUp] = useState(false);
  const [asking, setAsking] = useState(false);
  const runButton = useRef<HTMLButtonElement>(null);
  const [refusal, setRefusal] = useState<string | null>(null);
  // The query drops its next-page error at the next interval read, so the tab holds it.
  const [moreFailed, setMoreFailed] = useState(false);

  const list = useInfiniteQuery({
    queryKey: taskRunKeys.list(task),
    queryFn: ({ pageParam }) => listAgentTaskRuns(task.tenant, task.name, task.namespace, pageParam || undefined),
    initialPageParam: "",
    getNextPageParam: (last) => last.nextCursor || undefined,
    // An interval read reads each loaded page again, so the list keeps its length.
    // Another trigger can start a run at any time, so the interval never stops.
    refetchInterval: (q) => {
      const loaded = q.state.data?.pages.flatMap((p) => p.items) ?? [];
      const waits = requestId !== null && !gaveUp && !loaded.some((r) => r.requestId === requestId);
      return waits || loaded.some(isLiveRun) ? RUN_REFRESH_MS : TASK_REFRESH_MS;
    },
  });
  const runs = list.data?.pages.flatMap((p) => p.items) ?? [];
  const started = requestId ? runs.find((r) => r.requestId === requestId) : undefined;

  useEffect(() => {
    if (!requestId) return;
    const timer = window.setTimeout(() => setGaveUp(true), START_WAIT_MS);
    return () => window.clearTimeout(timer);
  }, [requestId]);

  const refresh = () => void queryClient.invalidateQueries({ queryKey: taskRunKeys.all(task) });

  const loadMore = async () => {
    setMoreFailed(false);
    setMoreFailed((await list.fetchNextPage()).isFetchNextPageError);
  };

  const closeDialog = useCallback(() => {
    setAsking(false);
    runButton.current?.focus();
  }, []);

  const onStarted = (id: string) => {
    setRefusal(null);
    setGaveUp(false);
    setRequestId(id);
    refresh();
    closeDialog();
  };

  const cancel = async (run: AgentTaskRun) => {
    if (!window.confirm(`Cancel the run ${run.id.slice(0, 8)} of ${task.name}?`)) return;
    setRefusal(null);
    try {
      await cancelAgentTaskRun(task.tenant, task.name, run.id, task.namespace);
    } catch (err) {
      setRefusal(refusalText(err, "The cancel was refused."));
    }
    refresh();
  };

  // The start route takes no namespace. It starts the accepted task of the name.
  const showStart = canWrite && task.acceptance.accepted;
  const disabled = task.spec.enabled === false;
  return (
    <Card
      title="Runs"
      headerRight={showStart && (
        <Button ref={runButton} size="sm" variant="primary" disabled={disabled} title={disabled ? "The task is disabled." : undefined} onClick={() => setAsking(true)}>
          Run now
        </Button>
      )}
    >
      {asking && <TenantTaskRunDialog task={task} onClose={closeDialog} onStarted={onStarted} />}
      <div className={styles.stack}>
        {refusal && <p role="alert">{refusal}</p>}
        {requestId && (
          <p role="status">
            {started ? (
              <>{runStateText(started)}. <Link to={taskHref(task, { run: started.id })}>Open the run</Link></>
            ) : gaveUp ? (
              "The start gave no run in 60 seconds. The task can have changed. Read the settings and start it again."
            ) : (
              "Waiting for the run…"
            )}
          </p>
        )}
        {list.isPending && <p>Loading runs…</p>}
        {list.error && !list.data && <p role="alert">The runs could not be read.</p>}
        {list.data && runs.length === 0 && <p>No runs yet.</p>}
        {runs.length > 0 && (
          <div className={styles.tableScroll}>
            <table className={styles.table}>
              <thead>
                <tr>
                  <th scope="col">Started</th>
                  <th scope="col">State</th>
                  <th scope="col">Trigger</th>
                  <th scope="col">Exit code</th>
                  <th scope="col">Ended</th>
                  {canWrite && <th scope="col">Action</th>}
                </tr>
              </thead>
              <tbody>
                {runs.map((r) => (
                  <tr key={r.id}>
                    <td>
                      <Link to={taskHref(task, { run: r.id })} title={new Date(r.startedAt).toLocaleString()}>{age(r.startedAt)}</Link>
                    </td>
                    <td className={r.state === "waiting_approval" ? styles.attention : undefined}>{runStateText(r)}</td>
                    <td>{r.trigger}</td>
                    <td>{r.exitCode ?? "-"}</td>
                    <td>{r.endedAt ? age(r.endedAt) : "-"}</td>
                    {canWrite && (
                      <td>
                        {isLiveRun(r) && <Button size="sm" onClick={() => void cancel(r)}>Cancel</Button>}
                      </td>
                    )}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
        {list.hasNextPage && moreFailed && <p role="alert">The next runs could not be read.</p>}
        {list.hasNextPage && (
          <div className={styles.actions}>
            <Button size="sm" disabled={list.isFetchingNextPage} onClick={() => void loadMore()}>Load more</Button>
          </div>
        )}
      </div>
    </Card>
  );
}

/** SettingsTab shows the task object, read only: its identity, its spec, and every condition. */
function SettingsTab({ task }: { task: AgentTask }) {
  const conditions = task.status.conditions ?? [];
  return (
    <div className={styles.stack}>
      <Card title="Object">
        <dl className={styles.facts}>
          <dt>Name</dt>
          <dd>{task.namespace}/{task.name}</dd>
          <dt>Principal</dt>
          <dd>{task.principal}</dd>
          <dt>Next start</dt>
          <dd>{task.status.nextFire ? new Date(task.status.nextFire).toLocaleString() : "None"}</dd>
          <dt>Granted writes</dt>
          <dd>{task.unattended.granted.join(", ") || "None"}</dd>
        </dl>
      </Card>
      <Card title="Spec">
        <TaskSpecFacts spec={task.spec} />
      </Card>
      <Card title="Conditions">
        {conditions.length === 0 && <p>No conditions yet.</p>}
        <ul className={styles.list}>
          {conditions.map((c) => (
            <li key={c.type}>
              <strong>{c.type}</strong> {c.status} · {c.reason}
              {c.message && <div>{c.message}</div>}
            </li>
          ))}
        </ul>
      </Card>
    </div>
  );
}
