import { useCallback, useEffect, useState } from "react";
import { useLocation, useParams, useNavigate, useSearchParams, Link } from "react-router-dom";
import { NotesCard } from "./NotesCard";
import { TargetApprovalsCard } from "../../components/assistant/TargetApprovalsCard";
import { useOptionalAuth } from "../../context/AuthContext";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { getPipelineJob, listRuns, tenantRunStreamUrl, type ListRunsParams } from "../../api/client";
import { ApiError, isRecordStoreUnreachable } from "../../hooks/useApi";
import { useEventStream } from "../../hooks/useEventStream";
import { useFrameQueue } from "../../hooks/useFrameQueue";
import { ForbiddenPage, GenericErrorPage, NotFoundPage, RecordStoreDisabledPage, RecordStoreUnreachablePage } from "../../components/RecoveryState";
import { Card } from "../../components/Card";
import { Tabs, tabPanelProps } from "../../components/Tabs";
import { countedTab } from "../../components/countedTab";
import { usePermissions, canAccessTenantPipeline } from "../../hooks/usePermissions";
import { age } from "../../components/activityTimeline.util";
import { lastPathSegment, stripTenantFolder } from "./jobPath";
import { jobTitle, relativeJob } from "./pageTitles";
import { FilterBar, FilterSelect, SearchBox, type FilterOption } from "../../components/FilterBar";
import JobBreadcrumbs from "./JobBreadcrumbs";
import { useDocumentTitle } from "../../hooks/useDocumentTitle";
import { RunDrawer } from "./RunDrawer";
import { MultibranchCard } from "./MultibranchCard";
import { JobHealthCard, NOT_COUNTED_NOTE } from "./JobHealthCard";
import { QualityTrendCard } from "./QualityTrendCard";
import { JobBadgeCard } from "./JobBadgeCard";
import { forgeFileHref, forgeTreeHref } from "./forgeLink";
import { RevisionLink } from "./RevisionLink";
import { TRIGGER_LABEL, changeRequestLabel, queueWaitMs, safeWebUrl, waitCountText } from "./runMeta";
import {
  DUPLICATE_RUN_NOTE,
  RUN_RESULTS,
  isTerminalRunStatus,
  runGlyph,
  runLabel,
  runResultLabel,
  runTone,
  type RunTone,
} from "../../components/runs/runGlyph";
import type {
  ChangeRequest,
  RunNotification,
  PipelineTemplateInfo,
  PipelineDependencyEdge,
  PipelineDefinition,
  JobDeclaredBy,
} from "../../types";
import { SecretsTab, useTenantSecrets } from "./SecretsTab";
import { credentialsKnown, groupSecrets } from "./tenantSecrets";
import styles from "./PipelinePage.module.css";

/** TABS_ID links each tab to its panel. */
const TABS_ID = "job";

const enc = (s: string) => encodeURIComponent(s);

function runHref(tenant: string, jobPath: string, runId: string): string {
  return `/pipelines/${enc(tenant)}/${enc(jobPath)}/${enc(runId)}`;
}

/** formatDuration renders a millisecond span as the two coarsest non-zero
 * units, dropping finer ones. */
function formatDuration(ms: number | undefined): string {
  if (ms === undefined || ms < 0) return "—";
  const totalSec = Math.round(ms / 1000);
  const h = Math.floor(totalSec / 3600);
  const m = Math.floor((totalSec % 3600) / 60);
  const s = totalSec % 60;
  if (h > 0) return `${h}h ${m}m`;
  if (m > 0) return `${m}m ${s}s`;
  return `${s}s`;
}

/** RESULT_OPTIONS lists the results a build can carry, for the Result filter. */
const RESULT_OPTIONS: FilterOption[] = RUN_RESULTS.map((value) => ({ value, label: runResultLabel(value) }));

/** TONE_CLASS colours a result badge. A badge names a finished run, so an info tone takes the idle fill. */
const TONE_CLASS: Record<RunTone, string> = {
  ok: styles.resultOk,
  bad: styles.resultBad,
  warn: styles.resultWarn,
  idle: styles.resultIdle,
  info: styles.resultIdle,
};

/** PrChip marks a run that builds a pull request. Its visible text is also its
 * accessible name, so the label stays in the name. */
function PrChip({ changeRequest }: { changeRequest: ChangeRequest }) {
  const title = changeRequest.title ? ` ${changeRequest.title}` : "";
  const label = `PR #${changeRequest.id}${title}`;
  const href = safeWebUrl(changeRequest.url);
  if (href) {
    return (
      <a href={href} target="_blank" rel="noreferrer" className={styles.prChip} title={changeRequestLabel(changeRequest)}>
        {label}
      </a>
    );
  }
  return (
    <span className={styles.prChip} title={changeRequestLabel(changeRequest)}>
      {label}
    </span>
  );
}

/**
 * ResultBadge shows a run's state word and tone. A DUPLICATE run shows its
 * status in place of any stored result, so it never reads as a live run.
 */
function ResultBadge({ status, result }: { status: string; result?: string }) {
  if (status !== "DUPLICATE" && !result) return <span className={styles.dim}>—</span>;
  const glyph = runGlyph({ status, result });
  return (
    <span
      className={`${styles.resultBadge} ${TONE_CLASS[runTone(glyph)]}`}
      title={glyph === "duplicate" ? DUPLICATE_RUN_NOTE : undefined}
    >
      {runLabel({ status, result })}
    </span>
  );
}

/**
 * renderTemplateRow renders the "Defined by" card's Template row for the
 * three cases where PipelineJobDetail.template is present. An
 * items-declared job (source "items") shows the name and version. A
 * marker-defined job with a run shows the name, the version, the marker
 * path, and the build the values came from, because a marker changes
 * between builds. A marker-defined job with no run yet shows the marker
 * path and states that the template resolves at the first build. The
 * fourth case — no template object at all, for a Jenkinsfile job with no
 * catalog template — is handled by the caller, which renders no row.
 */
function renderTemplateRow(template: PipelineTemplateInfo) {
  if (template.source === "items") {
    return (
      <>
        {template.name}
        {template.version ? ` v${template.version}` : ""}
      </>
    );
  }

  if (!template.name) {
    return (
      <>
        {template.markerPath}
        <div className={styles.dim}>Resolves at the first build.</div>
      </>
    );
  }

  return (
    <>
      {template.name}
      {template.version ? ` v${template.version}` : ""}
      {template.markerPath ? ` · ${template.markerPath}` : ""}
      {template.asOfBuild !== undefined ? ` · build ${template.asOfBuild}` : ""}
    </>
  );
}

/**
 * jobPageHref links the job page at its folder-qualified path. The
 * route takes the whole path, so the tenant folder stays in it.
 */
function jobPageHref(tenant: string, jobPath: string): string {
  return `/pipelines/${enc(tenant)}/${enc(jobPath)}`;
}

/**
 * renderDependencyRow renders one direction of the Triggers card's
 * dependency edges: a dt/dd pair naming each edge as tenant/job with its
 * result threshold, and "grant missing" for an edge whose grant is
 * false. Each link takes the edge's jobPath. It renders nothing for an
 * empty edge list, so the row does not appear at all.
 */
function renderDependencyRow(label: string, edges: PipelineDependencyEdge[]) {
  if (edges.length === 0) return null;
  return (
    <>
      <dt>{label}</dt>
      <dd>
        {edges.map((edge) => (
          <div key={`${edge.tenant}/${edge.job}`}>
            <Link to={jobPageHref(edge.tenant, edge.jobPath)}>
              {edge.tenant}/{edge.job}
            </Link>{" "}
            ({edge.result}
            {!edge.granted && <span className={styles.grantMissing}> · grant missing</span>})
            {edge.lastRun && (
              <>
                {" "}· last run{" "}
                {edge.lastRun.runId && edge.lastRun.jobPath ? (
                  <Link to={runHref(edge.lastRun.tenant, edge.lastRun.jobPath, edge.lastRun.runId)}>
                    {edge.lastRun.buildNumber != null ? `#${edge.lastRun.buildNumber}` : "view"}
                  </Link>
                ) : (
                  <>{edge.lastRun.buildNumber != null ? `#${edge.lastRun.buildNumber}` : edge.lastRun.tenant}</>
                )}
              </>
            )}
          </div>
        ))}
      </dd>
    </>
  );
}

/**
 * renderJenkinsfileRow renders the "Defined by" card's Jenkinsfile row
 * value. The row links to the file when the definition source is
 * "jenkinsfile", the commit and script path are present, and the forge
 * is known from the server or from a recognized GitHub or GitLab URL.
 * Every other case prints the repository and, when present, the short
 * commit as plain text, with no link. The text and the truncation do not
 * change.
 */
function renderJenkinsfileRow(definition: PipelineDefinition) {
  const { jenkinsfileRepo, jenkinsfileCommit, definitionPath } = definition;
  if (!jenkinsfileRepo) return null;
  const href = forgeFileHref(jenkinsfileRepo, definition.jenkinsfileForge, jenkinsfileCommit, definitionPath);
  const text = (
    <>
      {jenkinsfileRepo}
      {jenkinsfileCommit ? ` @ ${jenkinsfileCommit.slice(0, 7)}` : ""}
    </>
  );
  if (definition.source !== "jenkinsfile" || !href) {
    return text;
  }
  return (
    <a href={href} target="_blank" rel="noreferrer">
      {text}
    </a>
  );
}

/**
 * renderSourceInputRow renders the "Defined by" card's Source input row
 * value. A catalog item input prints the item name and the namespace as
 * text. A git or OCI input prints the URL and, when present, the first 12
 * characters of the revision. A git input links to the repository when
 * the forge is known from the server or from a recognized GitHub or GitLab
 * URL, and the revision is present. An OCI input never links.
 */
function renderSourceInputRow(declaredBy: JobDeclaredBy) {
  if (declaredBy.kind === "itemRef") {
    // catalogItem is optional in the schema, even for kind itemRef: the
    // required list holds only kind, name, and bundle. Fall back to the
    // name field instead of asserting the value.
    if (!declaredBy.catalogItem) return declaredBy.name;
    return `${declaredBy.catalogItem.name} (${declaredBy.catalogItem.namespace})`;
  }
  const url = declaredBy.kind === "gitSource" ? declaredBy.repoURL : declaredBy.ociRef;
  if (!url) return declaredBy.name;
  const href = declaredBy.kind === "gitSource" ? forgeTreeHref(url, declaredBy.forge, declaredBy.revision) : null;
  const revisionText = declaredBy.revision ? ` @ ${declaredBy.revision.slice(0, 12)}` : "";
  if (href) {
    return (
      <a href={href} target="_blank" rel="noreferrer">
        {url}
        {revisionText}
      </a>
    );
  }
  return `${url}${revisionText}`;
}

export default function PipelinePage() {
  const { tenant, job: jobParam } = useParams<{ tenant: string; job: string }>();
  const { pathname } = useLocation();
  const job = jobParam ? (lastPathSegment(pathname) ?? jobParam) : undefined;
  const viewer = useOptionalAuth()?.user?.subject ?? "";
  const navigate = useNavigate();
  const { data: permissions } = usePermissions();
  const [searchParams, setSearchParams] = useSearchParams();
  const [drawerOpen, setDrawerOpen] = useState(false);

  const branch = searchParams.get("branch") ?? "";
  const result = searchParams.get("result") ?? "";
  const actor = searchParams.get("actor") ?? "";
  const cause = searchParams.get("cause") ?? "";

  const setFilter = (key: string, value: string) =>
    setSearchParams((current) => {
      const next = new URLSearchParams(current);
      if (value) next.set(key, value);
      else next.delete(key);
      return next;
    });

  const clearFilters = () =>
    setSearchParams((current) => {
      const next = new URLSearchParams(current);
      ["branch", "result", "actor", "cause"].forEach((key) => next.delete(key));
      return next;
    });

  const jobQuery = useQuery({
    queryKey: ["pipelineJob", tenant, job],
    queryFn: () => getPipelineJob(tenant!, job!),
    enabled: !!tenant && !!job,
  });

  // run=1 comes from the Overview's Run a pipeline dialog. After the job and
  // the permissions load, the page opens the run drawer for a caller who may
  // run. The page then removes the parameter, so a refresh does not reopen it.
  const runRequested = searchParams.get("run") === "1";
  useEffect(() => {
    const data = jobQuery.data;
    if (!runRequested || !data || !permissions) return;
    const folderRel = stripTenantFolder(data.tenantFolder, data.jobPath);
    const may = canAccessTenantPipeline(permissions, data.tenant, "write", folderRel);
    const container = data.kind === "multibranch" || data.kind === "organizationFolder";
    if (may && !container) setDrawerOpen(true);
    setSearchParams(
      (current) => {
        const next = new URLSearchParams(current);
        next.delete("run");
        return next;
      },
      { replace: true },
    );
  }, [runRequested, jobQuery.data, permissions, setSearchParams]);

  useDocumentTitle(
    jobQuery.data && tenant ? jobTitle(tenant, jobQuery.data.tenantFolder, jobQuery.data.jobPath) : null,
  );

  const runsFilter: ListRunsParams = {
    branch: branch || undefined,
    result: result || undefined,
    actor: actor || undefined,
    cause: cause || undefined,
  };
  const runsQuery = useQuery({
    queryKey: ["pipelineRuns", tenant, job, runsFilter],
    queryFn: () => listRuns(tenant!, job!, runsFilter),
    enabled:
      !!tenant &&
      !!job &&
      !jobQuery.error &&
      jobQuery.data !== undefined &&
      jobQuery.data.kind !== "multibranch" &&
      jobQuery.data.kind !== "organizationFolder",
  });

  // The tenant's stream carries every job of that tenant, so the page keeps the
  // frames of its own job only. A wait frame reaches the Waiting card, which
  // reads the job detail.
  // The queue keeps every stream frame until the drain effect below reads it.
  // The page never reads lastEvent, because lastEvent drops all but the last
  // frame of a burst.
  const { onEvent: onRunEvent, drain: drainRunFrames, tick: runTick } = useFrameQueue<RunNotification>();
  const { readyState } = useEventStream<RunNotification>(
    tenant ? tenantRunStreamUrl(tenant) : null,
    tenant ? `pipelines:${tenant}` : null,
    ["run", "stage", "wait"],
    { onEvent: onRunEvent },
  );
  const queryClient = useQueryClient();

  // The runs table carries the filter the URL holds, so the key repeats
  // that filter to match the query's own key.
  const invalidateRuns = useCallback(() => {
    void queryClient.invalidateQueries({
      queryKey: [
        "pipelineRuns",
        tenant,
        job,
        {
          branch: branch || undefined,
          result: result || undefined,
          actor: actor || undefined,
          cause: cause || undefined,
        },
      ],
    });
  }, [queryClient, tenant, job, branch, result, actor, cause]);

  const invalidateJob = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: ["pipelineJob", tenant, job] });
  }, [queryClient, tenant, job]);

  // The stream replays nothing, so an open stream is the page's signal to
  // refetch both reads.
  useEffect(() => {
    if (readyState !== "open") return;
    invalidateRuns();
    invalidateJob();
  }, [readyState, invalidateRuns, invalidateJob]);

  // The drain reads every queued frame, and it refetches each read at most
  // once for the burst.
  useEffect(() => {
    const frames = drainRunFrames();
    if (frames.length === 0) return;
    let refetchRuns = false;
    let refetchJob = false;
    for (const ev of frames) {
      // The page matches the job path the URL holds, and renders no payload field.
      if (ev.data?.job_path !== job) continue;
      if (ev.type === "wait") {
        // A wait frame refetches the job read, which carries the Waiting card.
        refetchJob = true;
      } else if (ev.type === "run") {
        refetchRuns = true;
        // A terminal run (COMPLETED or DUPLICATE) moves the health values
        // and the Last 30 days card.
        if (isTerminalRunStatus(ev.data.status ?? "")) refetchJob = true;
      }
      // The page drops a stage frame: the table and the job read carry no
      // stage value.
    }
    if (refetchRuns) invalidateRuns();
    if (refetchJob) invalidateJob();
  }, [runTick, job, invalidateRuns, invalidateJob]);

  const secrets = useTenantSecrets(tenant ?? "", jobQuery.data?.tenantFolder, job);

  if (jobQuery.isLoading) {
    return (
      <div className={styles.page}>
        <div className={styles.loading}>Loading pipeline…</div>
      </div>
    );
  }

  const jobError = jobQuery.error;
  if (jobError instanceof ApiError && jobError.status === 403) return <ForbiddenPage />;
  if (jobError instanceof ApiError && jobError.status === 404) return <NotFoundPage />;
  if (isRecordStoreUnreachable(jobError)) return <RecordStoreUnreachablePage onRetry={() => void jobQuery.refetch()} />;
  if (jobError instanceof ApiError && jobError.status === 503) return <RecordStoreDisabledPage />;
  if (jobError) return <GenericErrorPage />;
  const jobDetail = jobQuery.data;
  if (!jobDetail) return <NotFoundPage />;

  const folderRelativeJobPath = stripTenantFolder(jobDetail.tenantFolder, jobDetail.jobPath);
  const canRun = canAccessTenantPipeline(permissions, jobDetail.tenant, "write", folderRelativeJobPath);
  const runs = runsQuery.data?.items ?? [];
  // One local keeps the narrowing the row guards establish.
  const definition = jobDetail.definition;
  const declaredBy = definition?.declaredBy;
  // A multibranch job or an organization folder holds branch jobs, not builds,
  // so it shows no build stats, no build filters, and no run table.
  const branchContainer = jobDetail.kind === "multibranch" || jobDetail.kind === "organizationFolder";
  const leaf = relativeJob(jobDetail.tenantFolder, jobDetail.jobPath).split("/").pop();
  const anyFilter = !!(branch || result || actor || cause);
  const showFilters = !branchContainer && (anyFilter || runs.length > 0);
  // A branch container with no definition and no template has nothing to show
  // in the Defined by card, so the card is omitted.
  const showDefinedBy = !(branchContainer && !definition && !jobDetail.template);

  const secretsView = secrets.query.isError ? undefined : secrets.query.data;
  const showSecrets = secrets.on && searchParams.get("tab") === "secrets";
  const selectTab = (id: string) => {
    setSearchParams((prev) => {
      const next = new URLSearchParams(prev);
      next.set("tab", id);
      return next;
    });
  };

  return (
    <div className={styles.page}>
      <div className={styles.pageHead}>
        <div className={styles.titleBlock}>
          <JobBreadcrumbs tenant={tenant!} tenantFolder={jobDetail.tenantFolder} jobPath={jobDetail.jobPath} />
          <h1 className={styles.pageTitle}>{leaf}</h1>
        </div>
        {canRun && !branchContainer && (
          <button type="button" className={styles.runBtn} onClick={() => setDrawerOpen(true)}>
            Run
          </button>
        )}
      </div>

      {jobDetail.pending && (
        <p className={styles.pendingNote} role="note">
          The bundle declares this job, but no cell has created it yet.
        </p>
      )}

      <div>
      {/* With no Secrets tab the page has one part, so it shows no tab row. */}
      {secrets.on && (
        <Tabs
          tabs={[
            { id: "overview", label: "Overview" },
            countedTab({
              id: "secrets", label: "Secrets", noun: ["credential", "credentials"],
              count: secretsView && credentialsKnown(secretsView) ? secretsView.credentials.length : undefined,
              problems: secretsView && groupSecrets(secretsView).count, failed: secrets.query.isError,
            }),
          ]}
          activeTab={showSecrets ? "secrets" : "overview"}
          onSelect={selectTab}
          idBase={TABS_ID}
          ariaLabel="Parts of the job"
        />
      )}
      {showSecrets ? (
        <div {...tabPanelProps(TABS_ID, "secrets")}>
          <SecretsTab query={secrets.query} tenant={tenant!} tenantFolder={jobDetail.tenantFolder} job={jobDetail.jobPath} />
        </div>
      ) : (
      <div {...(secrets.on ? tabPanelProps(TABS_ID, "overview") : {})} className={styles.panel}>
      <TargetApprovalsCard kind="job" targetRef={`${tenant}/${job}`} viewer={viewer} />
      <NotesCard mode="job" tenant={tenant ?? ""} job={job ?? ""} />

      {!branchContainer && (
      <section aria-label="Build health" className={styles.row}>
        {jobDetail.kind !== "multibranch" && jobDetail.kind !== "organizationFolder" && (
          <JobHealthCard tenant={tenant ?? ""} jobPath={jobDetail.jobPath} health={jobDetail.health} trend={jobDetail.trend} />
        )}
        <QualityTrendCard tenant={tenant ?? ""} jobPath={jobDetail.jobPath} qualityTrend={jobDetail.qualityTrend} window={jobDetail.trend} />
        {/* last30Days is null when the record store could not answer the
            window query; "Not available" then replaces every row, rather
            than a per-row dash that would read as "zero". */}
        <Card title="Last 30 days">
          <dl className={styles.kv}>
            <dt>Builds</dt>
            <dd>
              {jobDetail.last30Days ? jobDetail.last30Days.builds : <span className={styles.dim}>Not available</span>}
            </dd>
            <dt>Pass rate</dt>
            <dd>
              {!jobDetail.last30Days ? (
                <span className={styles.dim}>Not available</span>
              ) : jobDetail.last30Days.passRate !== undefined ? (
                `${Math.round(jobDetail.last30Days.passRate * 100)}%`
              ) : (
                <span className={styles.dim}>—</span>
              )}
            </dd>
            <dt>Median</dt>
            <dd>
              {!jobDetail.last30Days ? (
                <span className={styles.dim}>Not available</span>
              ) : jobDetail.last30Days.medianDurationMs !== undefined ? (
                formatDuration(jobDetail.last30Days.medianDurationMs)
              ) : (
                <span className={styles.dim}>—</span>
              )}
            </dd>
            <dt>Median queue wait</dt>
            <dd>
              {!jobDetail.last30Days ? (
                <span className={styles.dim}>Not available</span>
              ) : jobDetail.last30Days.medianQueueWaitMs !== undefined ? (
                formatDuration(jobDetail.last30Days.medianQueueWaitMs)
              ) : (
                <span className={styles.dim}>—</span>
              )}
            </dd>
            <dt>Slowest stage</dt>
            <dd>
              {!jobDetail.last30Days ? (
                <span className={styles.dim}>Not available</span>
              ) : jobDetail.last30Days.slowestStage ? (
                `${jobDetail.last30Days.slowestStage.name} (${formatDuration(jobDetail.last30Days.slowestStage.durationMs)})`
              ) : (
                <span className={styles.dim}>—</span>
              )}
            </dd>
          </dl>
          <p className={styles.cardNote}>{NOT_COUNTED_NOTE}</p>
        </Card>
      </section>
      )}

      <section aria-label="Definition" className={styles.row}>
        {showDefinedBy && (
        <Card title="Defined by">
          <dl className={styles.kv}>
            {definition?.declaredItem && (
              <>
                <dt>Declared item</dt>
                <dd>
                  <Link to={`/pipelines/${enc(tenant!)}/${enc(definition.declaredItem)}`}>
                    {relativeJob(jobDetail.tenantFolder, definition.declaredItem)}
                  </Link>
                </dd>
              </>
            )}
            {definition?.jenkinsfileRepo && (
              <>
                <dt>Jenkinsfile</dt>
                <dd>{renderJenkinsfileRow(definition)}</dd>
              </>
            )}
            {definition?.source === "inline" && (
              <>
                <dt>Script</dt>
                <dd>Inline, declared by the bundle item.</dd>
              </>
            )}
            {jobDetail.template && (
              <>
                <dt>Template</dt>
                <dd>{renderTemplateRow(jobDetail.template)}</dd>
              </>
            )}
            {definition?.profile && (
              <>
                <dt>Profile</dt>
                <dd>{definition.profile}</dd>
              </>
            )}
            {declaredBy && (
              <>
                <dt>Bundle</dt>
                <dd>
                  <Link to={`/catalog/bundles/${enc(declaredBy.bundle.namespace)}/${enc(declaredBy.bundle.name)}`}>
                    {declaredBy.bundle.name}
                  </Link>
                </dd>
                <dt>Source input</dt>
                <dd>{renderSourceInputRow(declaredBy)}</dd>
              </>
            )}
            {!jobDetail.definition && !jobDetail.template && (
              <dd className={styles.dim}>Not available.</dd>
            )}
          </dl>
        </Card>
        )}

        {jobDetail.waiting && jobDetail.waiting.length > 0 && (
          <Card title="Waiting">
            <dl className={styles.kv}>
              {jobDetail.waiting.map((w) => (
                <div key={w.runId}>
                  <dt>{w.kind === "cell" ? "Cell cap" : w.limit ?? "Limit"}</dt>
                  <dd>
                    {waitCountText(w)}, waiting since {new Date(w.since).toLocaleTimeString()}.{" "}
                    <span>Run {w.runId}</span>
                  </dd>
                </div>
              ))}
            </dl>
          </Card>
        )}

        <Card title="Triggers">
          <dl className={styles.kv}>
            <dt>Push</dt>
            <dd>{jobDetail.triggers?.push ? "Yes" : "No"}</dd>
            <dt>Pull request</dt>
            <dd>{jobDetail.triggers?.pullRequest ? "Yes" : "No"}</dd>
            <dt>Webhook</dt>
            <dd>{jobDetail.triggers?.webhook ? "Yes" : "No"}</dd>
            <dt>Schedule</dt>
            <dd>{jobDetail.triggers?.schedule ?? <span className={styles.dim}>—</span>}</dd>
            <dt>Concurrency</dt>
            <dd>{jobDetail.triggers?.concurrency ?? <span className={styles.dim}>—</span>}</dd>
            {renderDependencyRow("Upstream", jobDetail.dependencies.upstream)}
            {renderDependencyRow("Downstream", jobDetail.dependencies.downstream)}
          </dl>
        </Card>

      </section>

      <JobBadgeCard tenant={tenant!} jobPath={jobDetail.jobPath} kind={jobDetail.kind} jobLabel={folderRelativeJobPath} />

      {!branchContainer && <h2 className={styles.sectionTitle}>Builds</h2>}
      {showFilters && (
        <FilterBar
          onClear={clearFilters}
          clearDisabled={!anyFilter}
        >
          <SearchBox id="job-filter-branch" label="Branch" value={branch} onChange={(v) => setFilter("branch", v)} />
          <FilterSelect
            id="job-filter-result"
            label="Result"
            value={result}
            options={RESULT_OPTIONS}
            onChange={(v) => setFilter("result", v)}
          />
          <SearchBox id="job-filter-actor" label="Actor" value={actor} onChange={(v) => setFilter("actor", v)} />
          <SearchBox id="job-filter-cause" label="Cause" value={cause} onChange={(v) => setFilter("cause", v)} />
        </FilterBar>
      )}

      {branchContainer ? (
        <MultibranchCard tenant={tenant!} jobPath={jobDetail.jobPath} kind={jobDetail.kind} canScan={canRun} />
      ) : runsQuery.isLoading ? (
        <div className={styles.loading}>Loading builds…</div>
      ) : runs.length === 0 ? (
        <div className={styles.empty}>{anyFilter ? "No builds match this filter." : "This job has no builds yet."}</div>
      ) : (
        <Card>
          <div className={styles.tableScroll}>
            <table className={styles.buildsTable}>
              <thead>
                <tr>
                  <th>Build</th>
                  <th>Result</th>
                  <th>Branch</th>
                  <th>Commit</th>
                  <th>Cause</th>
                  <th>Duration</th>
                  <th>Queue</th>
                  <th>When</th>
                </tr>
              </thead>
              <tbody>
                {runs.map((run) => (
                  <tr key={run.runId}>
                    <td className={styles.nameCell}>
                      <Link className={styles.buildLink} to={runHref(tenant!, job!, run.runId)}>
                        #{run.buildNumber ?? "—"}
                      </Link>
                    </td>
                    <td>
                      <ResultBadge status={run.status} result={run.result} />
                    </td>
                    <td>
                      {run.branch ? (
                        <Link to={`/pipelines/${enc(tenant!)}/${enc(job!)}?branch=${enc(run.branch)}`}>{run.branch}</Link>
                      ) : (
                        <span className={styles.dim}>—</span>
                      )}
                      {run.changeRequest && <PrChip changeRequest={run.changeRequest} />}
                    </td>
                    <td>
                      {run.scmRevision ? (
                        <RevisionLink revision={run.scmRevision} repoUrl={run.scmUrl} forge={run.scmForge} length={7} />
                      ) : (
                        <span className={styles.dim}>—</span>
                      )}
                    </td>
                    <td title={run.triggerSource ? `Triggered by ${TRIGGER_LABEL[run.triggerSource]}` : undefined}>
                      {run.cause ?? <span className={styles.dim}>—</span>}
                    </td>
                    <td>{formatDuration(run.durationMs)}</td>
                    <td>{formatDuration(queueWaitMs(run))}</td>
                    <td>
                      {run.endedAt ? age(run.endedAt) : run.startedAt ? age(run.startedAt) : <span className={styles.dim}>—</span>}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </Card>
      )}

      </div>
      )}
      </div>

      {drawerOpen && (
        <RunDrawer
          tenant={tenant!}
          jobPath={job!}
          parameters={jobDetail.parameters ?? []}
          onClose={() => setDrawerOpen(false)}
          onSubmitted={(runId) => {
            setDrawerOpen(false);
            navigate(runHref(tenant!, job!, runId), { state: { requested: true } });
          }}
        />
      )}
    </div>
  );
}
