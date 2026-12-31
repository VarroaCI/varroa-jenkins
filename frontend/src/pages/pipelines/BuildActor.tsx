import { Link } from "react-router-dom";
import type { TaskActor } from "../../types/assistant";

const RUN_PREFIX = "run:";

/**
 * BuildActor names who started or cancelled a task run. A build that the reader
 * can read is a link. Any other build shows as the name of its tenant alone.
 */
export function BuildActor({ actor }: { actor: TaskActor }) {
  if (typeof actor === "string") {
    return actor.startsWith(RUN_PREFIX) ? <TenantBuild tenant={actor.slice(RUN_PREFIX.length)} /> : <bdi>{actor}</bdi>;
  }
  const { tenant, job, runId, buildNumber } = actor;
  if (!job || !runId || buildNumber === undefined) return <TenantBuild tenant={tenant} />;
  return (
    <Link to={`/pipelines/${[tenant, job, runId].map(encodeURIComponent).join("/")}`}>
      {job} #{buildNumber}
    </Link>
  );
}

function TenantBuild({ tenant }: { tenant: string }) {
  return <>A build of <bdi>{tenant}</bdi></>;
}
