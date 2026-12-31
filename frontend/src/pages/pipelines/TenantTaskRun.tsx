// TenantTaskRun shows one run of an agent task: its facts, its inputs, and its
// transcript. The output, the messages, and the usage are text of a sandbox, and
// an input can be text of a webhook or a forge, so each one renders as a text
// node. The run row comes from the run list, because no route reads one run. The
// state, the inputs, and the transcript come from the session routes.
import { Fragment, useState } from "react";
import { Link } from "react-router-dom";
import { keepPreviousData, useQuery, useQueryClient, type UseQueryResult } from "@tanstack/react-query";
import { cancelAgentTaskRun, getAgentTaskRun, getAssistantSession, listPullRequestRuns } from "../../api/client";
import { ApiError } from "../../hooks/useApi";
import { canAccessTenantPipeline, usePermissions } from "../../hooks/usePermissions";
import { Button } from "../../components/Button";
import { Card } from "../../components/Card";
import { waitsForWorker } from "../../components/assistant/activity";
import { actorText, labelFor, stateLine } from "../../components/assistant/labels";
import { TranscriptStream } from "../../components/assistant/TranscriptStream";
import { TranscriptView } from "../../components/assistant/TranscriptView";
import { emptyModel, type TranscriptModel } from "../../components/assistant/transcript";
import type { AgentTask, AgentTaskRun, AgentTaskRunDetail, AgentTaskRunList } from "../../types/agentTask";
import type { AssistantSession } from "../../types/assistant";
import { isLiveRun, refusalText, runStateText, runTriggerText, taskHref } from "./agentTaskText";
import { RUN_REFRESH_MS, findRun, pullRequestPollMs, taskRunKeys, type StartedRequest } from "./agentTaskRuns";
import { BuildActor } from "./BuildActor";
import { PullRequestRunsCard } from "./PullRequestRunsCard";
import { safeWebUrl } from "./runMeta";
import styles from "./TenantTaskPage.module.css";

/** TenantTaskRun renders one run of the task. */
export function TenantTaskRun({ task, runId }: { task: AgentTask; runId: string }) {
  const queryClient = useQueryClient();
  const canWrite = canAccessTenantPipeline(usePermissions().data, task.tenant, "write");
  const [model, setModel] = useState<TranscriptModel>(emptyModel());
  const [refusal, setRefusal] = useState<string | null>(null);
  // The last start of this page. The pull request reads poll faster until its row shows.
  const [started, setStarted] = useState<StartedRequest | null>(null);
  const detail = useQuery({
    queryKey: ["assistant-session", runId],
    queryFn: () => getAssistantSession(runId),
    retry: false,
    refetchInterval: (q) => (q.state.data && isLiveRun(q.state.data.session) ? RUN_REFRESH_MS : false),
  });
  const session = detail.data?.session;
  // The id in the address can name a session of another task. That session is not a run of this one.
  const ours = session?.kind === "agent_task" && session.principal === task.principal;
  const row = useQuery({
    // The state is a part of the key, so a new state reads the row again.
    queryKey: [...taskRunKeys.run(task, runId), session?.state ?? ""],
    queryFn: () => findRun(task, runId),
    enabled: ours,
    placeholderData: keepPreviousData,
  });
  // The detail names the pull request of the run. It answers for any run, so no walk of the run list
  // is needed. Only a run with a pull request reads the rows of that pull request.
  // Each refetch interval reads the other query from the cache. A query option cannot name the
  // other query, because react-query reads the interval while the query is still disabled.
  const runDetail: UseQueryResult<AgentTaskRunDetail> = useQuery({
    queryKey: taskRunKeys.detail(task, runId),
    queryFn: () => getAgentTaskRun(task.tenant, task.name, runId, task.namespace),
    enabled: ours,
    placeholderData: keepPreviousData,
    refetchInterval: (q) => pullRequestPollMs(
      queryClient.getQueryData<AgentTaskRunList>(taskRunKeys.pullRequest(task, q.state.data?.pullRequest?.number ?? 0)),
      q.state.data?.pullRequest?.activeRun,
      started,
      Date.now(),
    ),
  });
  const pullNumber = runDetail.data?.pullRequest?.number;
  const pullRequests: UseQueryResult<AgentTaskRunList> = useQuery({
    queryKey: taskRunKeys.pullRequest(task, pullNumber ?? 0),
    queryFn: () => listPullRequestRuns(task.tenant, task.name, task.namespace, pullNumber ?? 0),
    enabled: pullNumber !== undefined,
    placeholderData: keepPreviousData,
    refetchInterval: (q) => pullRequestPollMs(
      q.state.data,
      queryClient.getQueryData<AgentTaskRunDetail>(taskRunKeys.detail(task, runId))?.pullRequest?.activeRun,
      started,
      Date.now(),
    ),
  });

  if (detail.isPending) return <p>Loading the run…</p>;
  if (detail.error && !(detail.error instanceof ApiError && detail.error.status === 404) && !session) {
    return <p role="alert">The run could not be read.</p>;
  }
  if (!session || !ours) return <p role="status">This run is not available.</p>;

  const refresh = () => {
    void queryClient.invalidateQueries({ queryKey: ["assistant-session", runId] });
    void queryClient.invalidateQueries({ queryKey: taskRunKeys.all(task) });
  };
  const cancel = async () => {
    if (!window.confirm(`Cancel the run ${runId.slice(0, 8)} of ${task.name}?`)) return;
    setRefusal(null);
    try {
      await cancelAgentTaskRun(task.tenant, task.name, runId, task.namespace);
    } catch (err) {
      setRefusal(refusalText(err, "The cancel was refused."));
    }
    refresh();
  };

  const run = row.data;
  const inputs = Object.entries(session.context.inputs ?? {});
  return (
    <div className={styles.stack}>
      {session.state === "waiting_approval" && (
        <div className={styles.notice}>
          <strong>The run waits for approval.</strong>
          <Link to={taskHref(task, { tab: "approvals" })}>Review</Link>
        </div>
      )}
      {refusal && <p role="alert">{refusal}</p>}
      <Card
        title="Run"
        headerRight={canWrite && isLiveRun(session) && <Button size="sm" onClick={() => void cancel()}>Cancel</Button>}
      >
        <dl className={styles.facts}>
          <dt>State</dt>
          <dd>{stateText(session, run, model)}</dd>
          <dt>Trigger</dt>
          <dd>{runTriggerText(session.trigger)}</dd>
          {session.startedBy && (
            <>
              <dt>Started by</dt>
              <dd><BuildActor actor={session.startedBy} /></dd>
            </>
          )}
          <dt>Started</dt>
          <dd>{new Date(session.startedAt).toLocaleString()}</dd>
          <dt>Ended</dt>
          <dd>{session.endedAt ? new Date(session.endedAt).toLocaleString() : "Not yet"}</dd>
          {session.cancelledBy && (
            <>
              <dt>Cancelled by</dt>
              <dd><BuildActor actor={session.cancelledBy} /></dd>
            </>
          )}
          {run && (
            <>
              <dt>Exit code</dt>
              <dd>{run.exitCode ?? "None"}</dd>
            </>
          )}
          {run?.pullRequestUrl && (
            <>
              <dt>Pull request</dt>
              <dd><WebLink url={run.pullRequestUrl} /></dd>
            </>
          )}
          {(detail.data?.approvals ?? []).map((a) => (
            <Fragment key={a.id}>
              <dt>Approval</dt>
              <dd>{labelFor("approvalStates", a.state)}{a.resolvedBy ? ` by ${actorText(a.resolvedBy)}` : ""}</dd>
            </Fragment>
          ))}
          {run?.usage !== undefined && run.usage !== null && (
            <>
              <dt>Usage, as reported by the image</dt>
              <dd><pre className={styles.value}>{JSON.stringify(run.usage, null, 2)}</pre></dd>
            </>
          )}
        </dl>
        {row.error && !row.data && <p role="alert">The exit code, the usage, and the pull request could not be read.</p>}
        {row.isSuccess && row.data === null && (
          <p className={styles.meta}>This run is older than the runs that the page reads. Its exit code and usage do not show.</p>
        )}
      </Card>
      {runDetail.data?.pullRequest && (
        <PullRequestRunsCard
          task={task}
          runId={runId}
          state={runDetail.data.pullRequest}
          runs={pullRequests}
          onStarted={(requestId) => {
            setStarted({ requestId, at: Date.now() });
            refresh();
          }}
        />
      )}
      {inputs.length > 0 && (
        <Card title="Inputs">
          <div className={styles.inputs} role="region" aria-label="Inputs" tabIndex={0}>
            <dl className={styles.facts}>
              {inputs.map(([key, value]) => (
                <Fragment key={key}>
                  <dt>{key}</dt>
                  <dd><pre className={styles.value}>{typeof value === "string" ? value : JSON.stringify(value, null, 2)}</pre></dd>
                </Fragment>
              ))}
            </dl>
          </div>
        </Card>
      )}
      <Card title="Transcript">
        <div className={styles.transcript}>
          <TranscriptStream sessionId={runId} resumeFrom={0} onModel={setModel} onDone={refresh} />
          <TranscriptView model={model} sessionState={session.state} taskRun />
          <p className={styles.meta}>{stateLine(session.state, session.skipReason)}</p>
        </div>
      </Card>
    </div>
  );
}

/** WebLink links to a web address of a run. A value with any other scheme shows as text. */
function WebLink({ url }: { url: string }) {
  const href = safeWebUrl(url);
  return href ? <a href={href} target="_blank" rel="noopener noreferrer">{url}</a> : <>{url}</>;
}

/** stateText names the state of the run. The row is read again only at a new state, so the transcript tells when a wait for a worker ends. */
function stateText(session: AssistantSession, run: AgentTaskRun | null | undefined, model: TranscriptModel): string {
  const facts = run && run.state === session.state ? run : { ...session, errorCode: null };
  return runStateText({ ...facts, waitReason: session.state === "running" && waitsForWorker(model) ? "no_worker" : null });
}
