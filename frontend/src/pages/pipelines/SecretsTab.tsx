import { useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { getTenantSecrets } from "../../api/client";
import { Button } from "../../components/Button";
import { age } from "../../components/activityTimeline.util";
import { useFeatures } from "../../context/FeaturesContext";
import type { TenantSecretStatus, TenantSecretUse, TenantSecretsView } from "../../types";
import { SectionCard } from "./SectionCard";
import { eventPlace } from "./tenantProblems";
import {
  BAD_REFERENCE_TEXT, ENGINE_LABELS, credentialsKnown, engineHasProblem, engineText, groupSecrets, hasBadReference, isRefused,
} from "./tenantSecrets";
import styles from "./SecretsTab.module.css";

/** SECRETS_REFRESH_MS is the interval of the read. The operator checks the engine at the same interval. */
const SECRETS_REFRESH_MS = 30_000;

/** HEALTHY_ROWS is how many credentials with no problem show first. A tenant declares at most 64. */
const HEALTHY_ROWS = 20;

const USE_LABELS: Record<TenantSecretStatus["use"], string> = {
  pipeline: "Pipelines",
  agentTask: "Agent tasks",
};

/**
 * useTenantSecrets reads the engine credentials of a tenant. on answers whether the
 * page shows the Secrets tab: the feature is on, and the tenant is a Tenant with
 * pipelines. A controller with no cell has an empty folder and declares no
 * credential. With on false, the hook sends no request.
 */
export function useTenantSecrets(tenant: string, tenantFolder: string | undefined, job?: string) {
  const on = useFeatures().secretsEngine && !!tenantFolder;
  const query = useQuery({
    queryKey: ["tenant-secrets", tenant, job ?? ""],
    queryFn: () => getTenantSecrets(tenant, job),
    enabled: on,
    refetchInterval: SECRETS_REFRESH_MS,
  });
  return { on, query };
}

/** The place where the page shows a use: its tenant, its folder, and the job of a job page. */
interface Place {
  tenant: string;
  tenantFolder: string;
  job?: string;
}

/** EventLine names the time and the build of one event. It links the build when the answer names its run. */
function EventLine({ word, event, place }: { word: string; event: TenantSecretUse; place: Place }) {
  const label = eventPlace(event, place.tenantFolder, place.job);
  const enc = encodeURIComponent;
  return (
    <span className={styles.event}>
      <span title={new Date(event.at).toLocaleString()}>{word} {age(event.at)}</span>
      {label && " · "}
      {label && (event.runId && event.jobPath ? (
        <Link to={`/pipelines/${enc(place.tenant)}/${enc(event.jobPath)}/${enc(event.runId)}`}>{label}</Link>
      ) : (
        label
      ))}
    </span>
  );
}

function Kind({ credential }: { credential: TenantSecretStatus }) {
  return (
    <span className={styles.kind}>
      <span className={styles.mono}>{credential.kind}</span> · {USE_LABELS[credential.use] ?? credential.use}
    </span>
  );
}

function ProblemItem({ credential: c, badReference, place, noUse }: {
  credential: TenantSecretStatus; badReference: boolean; place: Place; noUse: string;
}) {
  const refused = isRefused(c);
  return (
    <li className={refused ? styles.problemBad : styles.problemWarn}>
      <div className={styles.problemHead}>
        <span className={styles.id}>{c.id}</span>
        {refused && <span className={styles.badgeBad}>Refused</span>}
        {badReference && <span className={styles.badgeWarn}>Reference not valid</span>}
        <Kind credential={c} />
      </div>
      {refused && <p>{c.lastRefusal?.text}</p>}
      {badReference && <p>{BAD_REFERENCE_TEXT}</p>}
      <div className={styles.events}>
        {c.lastRefusal && (
          <span className={styles.event}>
            <EventLine word="Refused" event={c.lastRefusal} place={place} />
            {!refused && `. ${c.lastRefusal.text}`}
          </span>
        )}
        {c.lastUse ? <EventLine word="Used" event={c.lastUse} place={place} /> : <span className={styles.event}>{noUse}</span>}
      </div>
    </li>
  );
}

function HealthyItem({ credential: c, place, noUse }: { credential: TenantSecretStatus; place: Place; noUse: string }) {
  return (
    <li className={styles.healthy}>
      <span className={styles.id}>{c.id}</span>
      <Kind credential={c} />
      <span className={styles.lastUse}>
        {c.lastUse ? <EventLine word="Used" event={c.lastUse} place={place} /> : <span className={styles.event}>{noUse}</span>}
      </span>
      {c.lastRefusal && (
        <span className={styles.older}>
          <EventLine word="Refused" event={c.lastRefusal} place={place} />
          {". "}{c.lastRefusal.text}
        </span>
      )}
    </li>
  );
}

/** Credentials shows the credentials with a problem first, and then the others. */
function Credentials({ view, place }: { view: TenantSecretsView; place: Place }) {
  const [all, setAll] = useState(false);
  const { problems, healthy } = groupSecrets(view);
  const noUse = place.job ? "No use by this job" : "No use on record";
  const rows = all ? healthy : healthy.slice(0, HEALTHY_ROWS);
  if (view.credentials.length === 0) {
    return credentialsKnown(view) ? <p className={styles.dim}>This tenant declares no credential.</p> : null;
  }
  return (
    <>
      {problems.length > 0 && (
        <>
          <h3 className={styles.group}>Needs attention</h3>
          <ul className={styles.list}>
            {problems.map((c) => <ProblemItem key={c.id} credential={c} badReference={hasBadReference(view, c)} place={place} noUse={noUse} />)}
          </ul>
        </>
      )}
      {healthy.length > 0 && (
        <>
          {problems.length > 0 && <h3 className={styles.group}>No problem</h3>}
          <ul className={styles.list}>
            {rows.map((c) => <HealthyItem key={c.id} credential={c} place={place} noUse={noUse} />)}
          </ul>
          {healthy.length > HEALTHY_ROWS && (
            <Button size="sm" variant="ghost" aria-expanded={all} onClick={() => setAll((v) => !v)}>
              {all ? "Show less" : `Show ${healthy.length - HEALTHY_ROWS} more`}
            </Button>
          )}
        </>
      )}
    </>
  );
}

/**
 * SecretsTab shows the state of the secrets engine and the credentials that the
 * tenant declares, with the problems first. The page reads the answer, because its
 * tab shows the count. The answer holds no role and no path.
 */
export function SecretsTab({
  query,
  tenant,
  tenantFolder,
  job,
}: Place & { query: Pick<ReturnType<typeof useTenantSecrets>["query"], "data" | "isError" | "refetch"> }) {
  const view = query.data;
  let body: ReactNode;
  if (query.isError) {
    body = (
      <p className={styles.dim}>
        The secrets could not be read.{" "}
        <Button size="sm" variant="ghost" onClick={() => void query.refetch()}>Retry</Button>
      </p>
    );
  } else if (!view) {
    body = <p className={styles.dim}>Loading secrets…</p>;
  } else {
    body = (
      <>
        <p className={styles.engine}>
          {view.engine !== "ready" && (
            <span className={engineHasProblem(view.engine) ? styles.badgeWarn : styles.badgeIdle}>
              {ENGINE_LABELS[view.engine]}
            </span>
          )}
          <span className={view.engine === "ready" ? styles.dim : styles.engineText}>{engineText(view)}</span>
        </p>
        <Credentials view={view} place={{ tenant, tenantFolder, job }} />
      </>
    );
  }
  return (
    <SectionCard title="Secrets" note={query.isError || !view ? undefined : groupSecrets(view).summary}>
      <div className={styles.body}>{body}</div>
    </SectionCard>
  );
}
