// ApprovalBar shows each approval that a task run of the build waits for, and
// its answer. The title and the branch are text of a sandbox, so each one
// renders as a text node.
import { useEffect, useId, useReducer, useState } from "react";
import { Button } from "../../components/Button";
import { useAssistant } from "../../components/assistant/AssistantProvider";
import { canDenyTask, taskApproveBlockReason } from "../../components/assistant/approvalHint";
import { canAccessTenantPipeline, usePermissions } from "../../hooks/usePermissions";
import { plural } from "../../lib/plural";
import type { RunAgentTask } from "../../types";
import { pushingText } from "./agentTaskRuns";
import { safeWebUrl } from "./runMeta";
import type { TaskApproval } from "./useTaskApprovals";
import styles from "./ApprovalBar.module.css";

export interface ApprovalBarProps {
  approvals: readonly TaskApproval[];
  /** True while the build itself waits for one of the approvals. */
  buildWaits: boolean;
  /** Shows the entry of a task run in the card Pipeline. */
  onShow: (entry: RunAgentTask) => void;
  /** Approves with the reason null, and else denies. It answers the text of a refusal, or null. */
  onDecide: (approval: TaskApproval, reason: string | null) => Promise<string | null>;
}

/** The longest delay that setTimeout holds. */
const MAX_DELAY_MS = 2 ** 31 - 1;

/** useExpiry renders the caller again at the nearest expiry, so no button stays after it. */
function useExpiry(approvals: readonly TaskApproval[]) {
  const [turn, render] = useReducer((n: number) => n + 1, 0);
  const now = Date.now();
  const next = Math.min(...approvals.map((a) => Date.parse(a.approval.expiresAt)).filter((at) => at > now));
  useEffect(() => {
    if (next === Infinity) return;
    const timer = setTimeout(render, Math.min(Math.max(next - Date.now(), 0), MAX_DELAY_MS));
    return () => clearTimeout(timer);
  }, [next, turn]);
}

/** ApprovalBar renders nothing with no approval. */
export function ApprovalBar({ approvals, buildWaits, onShow, onDecide }: ApprovalBarProps) {
  const titleId = useId();
  const perms = usePermissions().data;
  useExpiry(approvals);
  if (approvals.length === 0) return null;
  // The right to answer is the write right on the tenant of the task. The tenant of the build gives none.
  const canAnswer = (tenant: string | undefined) => tenant !== undefined && canAccessTenantPipeline(perms, tenant, "write");
  const readOnly = [...new Set(approvals.map((a) => a.entry.taskTenant))].filter((t) => t !== undefined && !canAnswer(t));
  return (
    <section className={styles.bar} aria-labelledby={titleId}>
      <h2 id={titleId} className={styles.title}>
        {buildWaits ? "The build waits for approval" : "An agent task waits for approval"}
      </h2>
      <ul className={styles.rows}>
        {approvals.map((a) => (
          <ApprovalRow
            key={a.approval.id}
            item={a}
            canAnswer={canAnswer(a.entry.taskTenant)}
            onShow={onShow}
            onDecide={onDecide}
          />
        ))}
      </ul>
      {perms && readOnly.length > 0 && (
        <p className={styles.note}>A person with write permission on the tenant {readOnly.join(" or ")} can answer.</p>
      )}
    </section>
  );
}

function ApprovalRow({ item, canAnswer, onShow, onDecide }: {
  item: TaskApproval;
  canAnswer: boolean;
  onShow: ApprovalBarProps["onShow"];
  onDecide: ApprovalBarProps["onDecide"];
}) {
  const { entry, approval } = item;
  const perms = usePermissions().data;
  const { paused } = useAssistant();
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState<"approve" | "deny" | null>(null);
  const [refusal, setRefusal] = useState<string | null>(null);
  const tenant = entry.taskTenant ?? "";
  const blocked = taskApproveBlockReason(approval, tenant, perms, paused);

  const decide = async (kind: "approve" | "deny") => {
    setBusy(kind);
    setRefusal(null);
    setRefusal(await onDecide(item, kind === "approve" ? null : reason));
    setBusy(null);
  };

  return (
    <li className={styles.row}>
      <p className={styles.what}>
        <strong>{entry.task}</strong>
        <Change tool={approval.tool} args={approval.arguments} />
        <a
          href={`#stage-${entry.stageId}`}
          className={styles.show}
          aria-label={`Show the change of ${entry.task}`}
          onClick={(e) => {
            e.preventDefault();
            onShow(entry);
          }}
        >
          Show the change
        </a>
      </p>
      {canAnswer && (
        <div className={styles.actions}>
          <Button variant="primary" size="sm" disabled={blocked !== null || busy !== null} onClick={() => void decide("approve")}>
            Approve
          </Button>
          <Button size="sm" disabled={!canDenyTask(approval, tenant, perms) || busy !== null} onClick={() => void decide("deny")}>
            Deny
          </Button>
          <input
            className={styles.reason}
            aria-label={`Reason for the denial of ${entry.task}`}
            placeholder="Reason for a denial"
            value={reason}
            maxLength={500}
            onChange={(e) => setReason(e.target.value)}
          />
        </div>
      )}
      {refusal && <p role="alert" className={styles.refusal}>{refusal}</p>}
      {canAnswer && blocked && <p className={styles.note}>{blocked}</p>}
      {busy === "approve" && <p role="status" className={styles.note}>{pushingText(approval.tool)}</p>}
    </li>
  );
}

/** Change names the change of a row. A follow-up has no title, so it names its commits and its pull request. */
function Change({ tool, args }: { tool: string; args: unknown }) {
  const a = (args ?? {}) as Record<string, unknown>;
  const text = (key: string) => (typeof a[key] === "string" ? (a[key] as string) : "");
  const url = safeWebUrl(text("pullRequestUrl"));
  const number = `#${typeof a.pullRequestNumber === "number" ? a.pullRequestNumber : ""}`;
  const commits = Array.isArray(a.commits) ? a.commits.length : 0;
  return (
    <>
      {tool === "update_pull_request" ? (
        <span>
          {plural(commits, "commit", "commits")} to pull request{" "}
          {url ? <a href={url} target="_blank" rel="noopener noreferrer">{number}</a> : number}
        </span>
      ) : (
        text("title") && <bdi>{text("title")}</bdi>
      )}
      {text("branch") && <bdi className={styles.branch}>{text("branch")}</bdi>}
    </>
  );
}
