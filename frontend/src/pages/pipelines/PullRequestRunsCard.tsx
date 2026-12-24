// PullRequestRunsCard shows the runs of one pull request of an agent task, newest
// first, with the state of the pull request. The state comes from the view of one
// run. Only the rows come from the run list, so a long list cannot hide the state.
import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { useMutation, useQueryClient, type UseQueryResult } from "@tanstack/react-query";
import { runAgentTask } from "../../api/client";
import { Button } from "../../components/Button";
import { Card } from "../../components/Card";
import { canAccessTenantPipeline, usePermissions } from "../../hooks/usePermissions";
import type { AgentTask, AgentTaskPullRequestState, AgentTaskRunList } from "../../types/agentTask";
import { TenantTaskRunDialog } from "./TenantTaskRunDialog";
import { causeText, followUpBlockReason, isLiveRun, refusalText, runStateText, taskHref } from "./agentTaskText";
import { START_WAIT_MS, taskRunKeys } from "./agentTaskRuns";
import { safeWebUrl } from "./runMeta";
import styles from "./PullRequestRunsCard.module.css";

export interface PullRequestRunsCardProps {
  task: AgentTask;
  /** The run that the page shows. It is marked in the rows. */
  runId: string;
  state: AgentTaskPullRequestState;
  runs: UseQueryResult<AgentTaskRunList>;
  /** Called with the request id of an accepted start from this card. */
  onStarted: (requestId: string) => void;
}

/** ROW_LIMIT is the number of runs that the card reads. */
export const ROW_LIMIT = 50;

/** PullRequestRunsCard renders the runs of one pull request. */
export function PullRequestRunsCard({ task, runId, state, runs, onStarted }: PullRequestRunsCardProps) {
  const queryClient = useQueryClient();
  const canWrite = canAccessTenantPipeline(usePermissions().data, task.tenant, "write");
  const [asking, setAsking] = useState(false);
  // The request id of the last start of this card. The page shows the wait for its row.
  const [lastStart, setLastStart] = useState<string | null>(null);
  const [gaveUp, setGaveUp] = useState(false);
  const items = runs.data?.items ?? [];
  // A live row can answer before the detail names the active run. Either one blocks the buttons.
  const liveRow = items.find(isLiveRun);
  const blockReason = followUpBlockReason(task, { ...state, activeRun: state.activeRun ?? liveRow?.id });
  const update = useMutation({
    mutationFn: () => runAgentTask(task.tenant, task.name, { pullRequest: state.number, update: true }),
    onSuccess: (res) => started(res.requestId),
  });

  // The wait for the row of a start ends after START_WAIT_MS. The same timer as the run page starts it.
  useEffect(() => {
    if (lastStart === null) return;
    setGaveUp(false);
    const timer = window.setTimeout(() => setGaveUp(true), START_WAIT_MS);
    return () => window.clearTimeout(timer);
  }, [lastStart]);

  const started = (requestId: string) => {
    update.reset();
    setLastStart(requestId);
    onStarted(requestId);
    void queryClient.invalidateQueries({ queryKey: taskRunKeys.all(task) });
  };
  const askUpdate = () => {
    if (!window.confirm(`Merge ${state.base} into ${state.branch}? A clean merge needs no approval.`)) return;
    update.mutate();
  };
  const waiting = lastStart !== null && !items.some((r) => r.requestId === lastStart);
  // The count shows for a task with the block, and for each task that has used a round.
  const showRounds = task.spec.outputs.pullRequest?.followUps !== undefined || state.rounds > 0;

  const href = safeWebUrl(state.url);
  const number = href ? <a href={href} target="_blank" rel="noopener noreferrer">#{state.number}</a> : `#${state.number}`;
  return (
    <Card title={<>Pull request {number}</>}>
      <div className={styles.stack}>
        <dl className={styles.facts}>
          <dt>Branch</dt>
          <dd><bdi>{state.branch}</bdi></dd>
          <dt>Base</dt>
          <dd><bdi>{state.base}</bdi></dd>
          {showRounds && (
            <>
              <dt>Automatic rounds</dt>
              <dd>{`${state.rounds} of ${state.maxRounds}`}</dd>
            </>
          )}
        </dl>
        {state.waitsForPerson && (
          <p role="status">
            <strong>Waits for a person</strong>. Three automatic runs did not make the pull request green.
            A request of a person starts the count again.
          </p>
        )}
        {canWrite && (
          <div className={styles.actions}>
            <Button size="sm" disabled={blockReason !== null} onClick={() => setAsking(true)}>Ask for changes</Button>
            <Button size="sm" disabled={blockReason !== null || update.isPending} onClick={askUpdate}>
              Update from {state.base}
            </Button>
          </div>
        )}
        {canWrite && blockReason && <p className={styles.meta}>{blockReason}</p>}
        {waiting && !gaveUp && <p role="status">The request is stored. The run appears here in some seconds.</p>}
        {waiting && gaveUp && (
          <p role="status">The start gave no run in 60 seconds. The task can have changed. Read the settings and start it again.</p>
        )}
        {update.isError && <p role="alert">{refusalText(update.error, "The request was refused.")}</p>}
        {asking && (
          <TenantTaskRunDialog
            task={task}
            pullRequest={state.number}
            onClose={() => setAsking(false)}
            onStarted={(requestId) => {
              setAsking(false);
              started(requestId);
            }}
          />
        )}
        {runs.error && !runs.data && <p role="alert">The runs of the pull request could not be read.</p>}
        {runs.data && items.length === 0 && <p>No runs yet.</p>}
        {items.length > 0 && (
          <ul className={styles.rows} aria-label="Runs of the pull request">
            {items.map((r) => (
              <li key={r.id} className={styles.row}>
                <Link
                  className={styles.time}
                  to={taskHref(task, { run: r.id })}
                  aria-current={r.id === runId ? "true" : undefined}
                >
                  {new Date(r.startedAt).toLocaleString()}
                </Link>
                <span className={styles.state}>{runStateText(r)}</span>
                <span className={styles.cause}>
                  {causeText(r.followUp)}
                  {r.id === runId && <span className={styles.here}> This run</span>}
                </span>
              </li>
            ))}
          </ul>
        )}
        {items.length >= ROW_LIMIT && runs.data?.nextCursor && (
          <p className={styles.meta}>The card shows the newest {ROW_LIMIT} runs.</p>
        )}
      </div>
    </Card>
  );
}
