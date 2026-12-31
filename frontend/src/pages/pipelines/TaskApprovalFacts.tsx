// TaskApprovalFacts shows the change that an approval of a task run covers. The
// task page and the build page share it. The arguments are text of a sandbox, so
// each one renders as a text node.
import { plural } from "../../lib/plural";
import { safeWebUrl } from "./runMeta";
import styles from "./TenantTaskPage.module.css";

/** TaskApprovalFacts shows the change of an approval. A follow-up has its own view. A value of another type shows as empty. */
export function TaskApprovalFacts({ tool, args }: { tool: string; args: unknown }) {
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
