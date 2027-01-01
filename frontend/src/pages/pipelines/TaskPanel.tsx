// TaskPanel shows the task runs of one stage. The result, the error, and the
// facts of a change are text of a sandbox, so each one renders as a text node.
import { useId, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { Bot, X } from "lucide-react";
import { plural } from "../../lib/plural";
import type { RunAgentTask } from "../../types";
import { useNow } from "../overview/useNow";
import { BuildActor } from "./BuildActor";
import { formatDuration } from "./JobTree";
import { safeWebUrl } from "./runMeta";
import { attemptText, entryKey, isLiveTask, isShortEntry, resultPreview, taskReason, taskState } from "./runTasks";
import type { StageNode } from "./stageTree";
import { TaskApprovalFacts } from "./TaskApprovalFacts";
import type { TaskApproval } from "./useTaskApprovals";
import styles from "./TaskPanel.module.css";

export interface TaskPanelProps {
  entries: readonly RunAgentTask[];
  approvals: readonly TaskApproval[];
  node: StageNode;
  onClose: () => void;
}

/** TaskPanel is the detail of one task node. Its opener keeps the focus. */
export function TaskPanel({ entries, approvals, node, onClose }: TaskPanelProps) {
  return (
    <section
      className={styles.panel}
      aria-label={`Agent tasks in ${node.name}`}
      data-panel={node.id}
      onKeyDown={(e) => {
        if (e.key !== "Escape") return;
        e.stopPropagation();
        onClose();
      }}
    >
      <button type="button" className={styles.close} aria-label="Close the task details" onClick={onClose}>
        <X size={16} aria-hidden="true" />
      </button>
      {entries.map((e) => <TaskRunBlock key={entryKey(e)} entry={e} approvals={approvals} />)}
    </section>
  );
}

/** TaskRunBlock shows each fact that the entry holds. A short entry has the task and the state alone. */
export function TaskRunBlock({ entry: e, approvals }: { entry: RunAgentTask; approvals: readonly TaskApproval[] }) {
  const titleId = useId();
  const { label, tone } = taskState(e.state);
  const short = isShortEntry(e);
  const reason = taskReason(e);
  const facts: [string, ReactNode][] = [];
  if (!short) {
    if (e.startMode) facts.push(["Start mode", e.startMode === "started" ? "Started" : "Waited"]);
    const attempt = attemptText(e);
    if (attempt) facts.push(["Attempt", attempt]);
    if (reason) facts.push(["Reason", reason]);
    if (e.startedAt && isLiveTask(e)) facts.push(["Elapsed", <Elapsed key="elapsed" since={e.startedAt} />]);
    if (e.startedAt && e.endedAt) facts.push(["Duration", formatDuration(Date.parse(e.endedAt) - Date.parse(e.startedAt))]);
    if (e.exitCode !== undefined) facts.push(["Exit code", e.exitCode]);
    if (e.pullRequestUrl) facts.push(["Pull request", <WebLink key="pr" url={e.pullRequestUrl} />]);
    if (e.cancelledBy) facts.push(["Cancelled by", <BuildActor key="by" actor={e.cancelledBy} />]);
  }
  const changes = short ? [] : approvals.filter((a) => a.entry.runId === e.runId);
  return (
    <article className={styles.block} aria-labelledby={titleId}>
      <h3 id={titleId} className={styles.title}>
        <Bot size={16} aria-hidden="true" />
        <span className={styles.name}>{e.task}</span>
        <span className={`${styles.pill} ${styles[`tone_${tone}`]}`}>{label}</span>
      </h3>
      {facts.length > 0 && (
        <dl className={styles.facts}>
          {facts.map(([name, value]) => (
            <div key={name}>
              <dt>{name}</dt>
              <dd>{value}</dd>
            </div>
          ))}
        </dl>
      )}
      {!short && e.result !== undefined && <Result value={e.result} />}
      {changes.map(({ approval: a }) => (
        <div key={a.id} className={styles.change}>
          <TaskApprovalFacts tool={a.tool} args={a.arguments} />
        </div>
      ))}
      {!short && e.url && <TaskRunLink url={e.url} />}
    </article>
  );
}

function Elapsed({ since }: { since: string }) {
  return <>{formatDuration(Math.max(0, useNow(1000) - Date.parse(since)))}</>;
}

function Result({ value }: { value: unknown }) {
  const p = resultPreview(value);
  return (
    <div className={styles.result}>
      <h4>Result</h4>
      {p.kind === "map" && (
        <dl className={styles.facts}>
          {p.rows.map(([key, text], i) => (
            <div key={i}>
              <dt>{key}</dt>
              <dd className={styles.value}>{text}</dd>
            </div>
          ))}
        </dl>
      )}
      {p.kind === "list" && (
        <ul className={styles.items}>
          {p.items.map((text, i) => <li key={i} className={styles.value}>{text}</li>)}
        </ul>
      )}
      {p.kind === "value" && <p className={styles.value}>{p.text}</p>}
      {p.kind !== "value" && p.more > 0 && (
        <p className={styles.more}>
          {p.kind === "map" ? plural(p.more, "more key", "more keys") : plural(p.more, "more item", "more items")}
        </p>
      )}
    </div>
  );
}

/** WebLink links to a web address. A value with any other scheme shows as text. */
function WebLink({ url }: { url: string }) {
  const href = safeWebUrl(url);
  return href ? <a href={href} target="_blank" rel="noopener noreferrer">{url}</a> : <>{url}</>;
}

/** TaskRunLink opens the task run page. An address of this dashboard opens with no reload. */
function TaskRunLink({ url }: { url: string }) {
  const href = safeWebUrl(url);
  if (!href) return null;
  const at = new URL(href);
  return at.origin === window.location.origin
    ? <Link className={styles.open} to={at.pathname + at.search + at.hash}>Open the task run</Link>
    : <a className={styles.open} href={href}>Open the task run</a>;
}
