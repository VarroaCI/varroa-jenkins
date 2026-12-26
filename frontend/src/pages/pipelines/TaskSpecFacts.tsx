// TaskSpecFacts shows the spec of an agent task as read-only text. The Settings
// tab and the review of an unattended grant share it, so an operator grants what
// the Settings tab shows. A credential names its Secret key or its
// declaration, and never a value.
import type { ReactNode } from "react";
import type { AgentTaskReach, AgentTaskSpec } from "../../types/agentTask";
import { CAUSE_LABELS, triggerText } from "./agentTaskText";
import styles from "./TenantTaskPage.module.css";

/** TaskSpecFacts renders each field of the spec that decides what a run can do. */
export function TaskSpecFacts({ spec }: { spec: AgentTaskSpec }) {
  const limits = spec.limits ?? {};
  const out = spec.outputs;
  return (
    <dl className={styles.facts}>
      <dt>Enabled</dt>
      <dd>{spec.enabled === false ? "No" : "Yes"}</dd>
      <dt>Image</dt>
      <dd>{spec.image}</dd>
      <dt>Command</dt>
      <dd><pre className={styles.value}>{JSON.stringify(spec.command)}</pre></dd>
      <dt>Environment</dt>
      <dd>{lines((spec.env ?? []).map((e) => `${e.name}=${e.value ?? ""}`))}</dd>
      <dt>Goal</dt>
      <dd>{spec.goal ? <pre className={styles.value}>{spec.goal}</pre> : "None"}</dd>
      <dt>Model</dt>
      <dd>{spec.model || "None"}</dd>
      <dt>Data sharing</dt>
      <dd>{spec.dataSharing ?? "Default"}</dd>
      <dt>Triggers</dt>
      <dd>{lines((spec.triggers ?? []).map(triggerText))}</dd>
      <dt>Workspace</dt>
      <dd>{spec.workspace ? `${spec.workspace.repository}${spec.workspace.ref ? ` at ${spec.workspace.ref}` : ""}` : "None"}</dd>
      <dt>Reach</dt>
      <dd>{lines((spec.reach ?? []).map(reachText))}</dd>
      <dt>Outputs</dt>
      <dd>
        {lines([
          ...(out.notes ? ["Notes"] : []),
          ...(out.issues
            ? [`Issues: ${out.issues.repo} (${out.issues.forge})${out.issues.labels?.length ? `, labels ${out.issues.labels.join(", ")}` : ""}`]
            : []),
          ...(out.webhook ? ["Webhook"] : []),
          ...(out.review ? ["Review"] : []),
          ...(out.pullRequest ? [`Pull request into ${out.pullRequest.base || "the default branch"}`] : []),
          ...(out.pullRequest?.followUps
            ? [`Automatic follow-ups: ${out.pullRequest.followUps.causes.map((c) => CAUSE_LABELS[c] ?? c).join(", ")}`]
            : []),
        ])}
      </dd>
      <dt>Limits</dt>
      <dd>
        {lines([
          `Timeout: ${limits.timeout ?? "default"}`,
          `CPU: ${limits.cpu ?? "default"}`,
          `Memory: ${limits.memory ?? "default"}`,
          `Runs at one time: ${limits.concurrency ?? "default"} (${limits.concurrencyPolicy ?? "default"})`,
          `Runs in a day: ${limits.runsPerDay ?? "default"}`,
        ])}
      </dd>
      <dt>Unattended writes</dt>
      <dd>{lines(spec.unattended ?? [])}</dd>
    </dl>
  );
}

/** lines shows one value on each line, or None. */
function lines(values: string[]): ReactNode {
  if (values.length === 0) return "None";
  return values.map((v, i) => <div key={i} className={styles.line}>{v}</div>);
}

/** reachText names a host with each option that widens what a run can send to it. */
function reachText(r: AgentTaskReach): string {
  const parts = [`${r.scheme ?? "https"}://${r.host}${r.port ? `:${r.port}` : ""}`];
  if (r.credential) {
    const { secretRef, engineCredential, header, prefix } = r.credential;
    const source = secretRef ? `${secretRef.name}/${secretRef.key}` : `${engineCredential} of the secrets engine`;
    const sent = [header && `in ${header}`, prefix && `with the prefix "${prefix.trim()}"`].filter(Boolean).join(" ");
    parts.push(`credential ${source}${sent ? ` ${sent}` : ""}`);
  }
  if (r.env) parts.push(`variable ${r.env}`);
  if (r.passthrough) parts.push("passthrough");
  if (r.allowForks) parts.push("also for forks");
  return parts.join(" · ");
}
