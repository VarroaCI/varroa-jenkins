// TenantTaskApprovals lists the runs of one agent task that wait for approval,
// with the change that each one asks for. The arguments are text of a sandbox, so
// each one renders as a text node. Approve and Deny show only to a viewer who
// holds the tenant write check. The server checks every decision again.
import { useState } from "react";
import { Link } from "react-router-dom";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { approveAssistantApproval, denyAssistantApproval, listAssistantApprovals } from "../../api/client";
import { ApiError } from "../../hooks/useApi";
import { canAccessTenantPipeline, usePermissions } from "../../hooks/usePermissions";
import { Button } from "../../components/Button";
import { Card } from "../../components/Card";
import { useAssistant } from "../../components/assistant/AssistantProvider";
import { canDenyTask, taskApproveBlockReason } from "../../components/assistant/approvalHint";
import { labelFor } from "../../components/assistant/labels";
import { plural } from "../../lib/plural";
import type { AgentTask } from "../../types/agentTask";
import type { AssistantApproval } from "../../types/assistant";
import { refusalText, taskHref } from "./agentTaskText";
import { safeWebUrl } from "./runMeta";
import { RUN_REFRESH_MS, listWaitingRuns, taskRunKeys } from "./agentTaskRuns";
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
    try {
      const { result } = reason === null
        ? await approveAssistantApproval(a.id)
        : await denyAssistantApproval(a.id, { reason });
      setNotice(reason === null
        ? { id: a.id, run: a.sessionId, text: result.isError ? result.content : openedText(a.tool), failed: result.isError }
        : { id: a.id, run: a.sessionId, text: "The approval is denied.", failed: false });
    } catch (err) {
      setNotice({ id: a.id, run: a.sessionId, text: decisionError(err), failed: true });
    }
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
      <PullRequestFacts tool={approval.tool} args={approval.arguments} />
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

/** openedText is the notice after a push. A follow-up only adds commits. */
function openedText(tool: string): string {
  return tool === "update_pull_request" ? "The commits are on the pull request." : "The pull request is open.";
}

/** pushingText is the text while a push runs. */
function pushingText(tool: string): string {
  return tool === "update_pull_request" ? "Varroa pushes the commits to the pull request…" : "Varroa pushes the branch and opens the pull request…";
}

/** PullRequestFacts shows the change of an approval. A follow-up has its own view. A value of another type shows as empty. */
function PullRequestFacts({ tool, args }: { tool: string; args: unknown }) {
  if (tool === "update_pull_request") return <FollowUpFacts args={args} />;
  const a = (args ?? {}) as Record<string, unknown>;
  const text = (key: string) => (typeof a[key] === "string" ? (a[key] as string) : "");
  const count = (key: string) => (typeof a[key] === "number" ? (a[key] as number) : 0);
  const commits = (Array.isArray(a.commits) ? a.commits : []) as { sha?: unknown; subject?: unknown }[];
  const files = Array.isArray(a.files) ? a.files : [];
  return (
    <>
      <dl className={styles.facts}>
        <dt>Repository</dt>
        <dd><bdi>{text("repo")}</bdi></dd>
        <dt>Base</dt>
        <dd>{text("base") ? <bdi>{text("base")}</bdi> : "The default branch"}</dd>
        <dt>Branch</dt>
        <dd><bdi>{text("branch")}</bdi></dd>
        <dt>Title</dt>
        <dd><bdi>{text("title")}</bdi></dd>
        {text("body") && (
          <>
            <dt>Text</dt>
            <dd><pre className={styles.value}>{text("body")}</pre></dd>
          </>
        )}
        <dt>Size</dt>
        <dd>
          {plural(files.length, "file", "files")}, +{count("insertions")} −{count("deletions")} lines
        </dd>
      </dl>
      <div>
        <strong>{plural(commits.length, "commit", "commits")}</strong>
        <ul className={styles.changes} aria-label="Commits">
          {commits.map((c, i) => (
            <li key={i}><code>{String(c.sha ?? "").slice(0, 12)}</code> <bdi>{String(c.subject ?? "")}</bdi></li>
          ))}
        </ul>
      </div>
      <div>
        <strong>{plural(files.length, "changed file", "changed files")}</strong>
        <ul className={styles.changes} aria-label="Changed files">
          {files.map((f, i) => <li key={i}><bdi>{String(f)}</bdi></li>)}
        </ul>
      </div>
    </>
  );
}

/** decisionError names the refusal of a decision. A 409 with the code assistant_busy means that another decision runs. */
function decisionError(err: unknown): string {
  if (!(err instanceof ApiError)) return "The decision was refused.";
  if (err.status === 409 && err.code === "assistant_busy") return "Another person is approving this run.";
  if (err.code === "approval_expired") return "This approval expired.";
  if (err.code === "kill_switch") return labelFor("errorCodes", "kill_switch");
  if (err.status === 404) return "This approval is not available.";
  return refusalText(err, "The decision was refused.");
}

/** FollowUpFacts shows the commits that a follow-up adds to an open pull request. The files in
 * conflict come first. Each name is text, not a link. */
function FollowUpFacts({ args }: { args: unknown }) {
  const a = (args ?? {}) as Record<string, unknown>;
  const text = (key: string) => (typeof a[key] === "string" ? (a[key] as string) : "");
  const count = (key: string) => (typeof a[key] === "number" ? (a[key] as number) : 0);
  const commits = (Array.isArray(a.commits) ? a.commits : []) as { sha?: unknown; subject?: unknown }[];
  const strings = (key: string) => (Array.isArray(a[key]) ? (a[key] as unknown[]).map(String) : []);
  const conflicts = strings("conflicts");
  const names = [...conflicts, ...strings("files").filter((f) => !conflicts.includes(f))];
  const number = count("pullRequestNumber");
  const url = safeWebUrl(text("pullRequestUrl"));
  return (
    <>
      <p>
        <strong>Adds {plural(commits.length, "commit", "commits")} to pull request </strong>
        {url ? <a href={url} target="_blank" rel="noreferrer">#{number}</a> : <>#{number}</>}
      </p>
      <dl className={styles.facts}>
        <dt>Repository</dt>
        <dd><bdi>{text("repo")}</bdi></dd>
        <dt>Branch</dt>
        <dd><bdi>{text("branch")}</bdi></dd>
        <dt>Size</dt>
        <dd>
          {plural(strings("files").length, "file", "files")}, +{count("insertions")} −{count("deletions")} lines
        </dd>
      </dl>
      <div>
        <strong>{plural(commits.length, "commit", "commits")}</strong>
        <ul className={styles.changes} aria-label="Commits">
          {commits.map((c, i) => (
            <li key={i}><code>{String(c.sha ?? "").slice(0, 12)}</code> <bdi>{String(c.subject ?? "")}</bdi></li>
          ))}
        </ul>
      </div>
      <div>
        <strong>{plural(names.length, "changed file", "changed files")}</strong>
        <ul className={styles.changes} aria-label="Changed files">
          {names.map((f) => (
            <li key={f}>
              <bdi>{f}</bdi>{conflicts.includes(f) && " was in conflict"}
            </li>
          ))}
        </ul>
      </div>
    </>
  );
}
