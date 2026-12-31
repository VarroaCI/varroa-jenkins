import { Fragment, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useParams, useSearchParams, Link } from "react-router-dom";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { getTenant, getTenantCell, listFleetLocks, listPipelines, listRunners, tenantRunStreamUrl } from "../../api/client";
import type { TenantEntry } from "../../api/client";
import { ApiError, isRecordStoreUnreachable } from "../../hooks/useApi";
import { canAccessTenantPipeline, canDoGlobal, usePermissions } from "../../hooks/usePermissions";
import { useAssistant } from "../../components/assistant/AssistantProvider";
import { useDocumentTitle } from "../../hooks/useDocumentTitle";
import { useEventStream } from "../../hooks/useEventStream";
import {
  ForbiddenPage,
  GenericErrorPage,
  NoPipelinesPage,
  NotFoundPage,
  RecordStoreDisabledPage,
  RecordStoreUnreachablePage,
} from "../../components/RecoveryState";
import { Button } from "../../components/Button";
import { Tabs, tabDomId, tabPanelProps } from "../../components/Tabs";
import { countedTab } from "../../components/countedTab";
import { age } from "../../components/activityTimeline.util";
import { useFeatures } from "../../context/FeaturesContext";
import { useClusters, coreOf } from "../../hooks/useClusters";
import { controllerRoute } from "../../routing";
import { holderOf, holdsLock } from "../../lib/fleetLocks";
import { plural } from "../../lib/plural";
import type { FleetLock, RunNotification, RunnerEntry, RunningRun, TenantCell } from "../../types";
import JobTree, { formatDuration } from "./JobTree";
import { breakablePath } from "./breakablePath";
import TenantCellCard, { CELL_STATE_LABELS } from "./TenantCellCard";
import TenantAgentCard, { TenantAgentLink } from "./TenantAgentCard";
import TenantTasksCard, { useTenantTasks } from "./TenantTasksCard";
import { NeedsAttention } from "./NeedsAttention";
import { SectionCard } from "./SectionCard";
import { SecretsTab, useTenantSecrets } from "./SecretsTab";
import { credentialsKnown, groupSecrets } from "./tenantSecrets";
import {
  lockProblems, placementProblems, runnerProblems, secretProblems, taskProblems, type HomeTab,
} from "./tenantProblems";
import ProposePipelineCard from "./ProposePipelineCard";
import { buildJobTree, defaultOpenPaths, visibleRows } from "./jobTree";
import { relativeJob, tenantTitle } from "./pageTitles";
import styles from "./TenantHome.module.css";

/** DEFAULT_OPEN_LEVELS is how many folder levels a first load unfolds. The
 * value counts levels, so two means node depth 0 and node depth 1. */
const DEFAULT_OPEN_LEVELS = 2;

/** MANY_JOBS is the number of jobs above which a first load keeps each folder
 * closed. Two open levels of such a tenant fill more than one screen. */
const MANY_JOBS = 30;

/** PART_TITLES names the card of each part that needs a cell. */
const PART_TITLES: Record<Exclude<HomeTab, "tasks">, string> = {
  pipelines: "Pipelines",
  secrets: "Secrets",
  locks: "Locks",
  runners: "Runners",
};

/** TABS_ID links each tab to its panel. */
const TABS_ID = "tenant-home";

/** RUN_EVENT_WINDOW_MS bounds the tenant read to one request per window. One
 * build writes in bursts, and one read answers every event of a burst. */
const RUN_EVENT_WINDOW_MS = 2000;

const enc = (s: string) => encodeURIComponent(s);

function jobHref(tenant: string, jobPath: string): string {
  return `/pipelines/${enc(tenant)}/${enc(jobPath)}`;
}

function runHref(tenant: string, jobPath: string, runId: string): string {
  return `${jobHref(tenant, jobPath)}/${enc(runId)}`;
}

/** PILL_CLASS maps each cell-hosting state to the pill's colour pair. The
 * text carries the state, and the colour supports it only. */
const PILL_CLASS: Record<keyof typeof CELL_STATE_LABELS, string> = {
  placed: styles.cellPillOk,
  moving: styles.cellPillInfo,
  rehydrating: styles.cellPillInfo,
  unplaced: styles.cellPillWarn,
};

function pillClassName(state: keyof typeof CELL_STATE_LABELS): string {
  return PILL_CLASS[state];
}

/**
 * CellMeta names what the pill does not: a member cluster, the other tenants
 * on the cell, the free slots, a warning, and a link to the cell. It shows
 * nothing for a tenant with no cell.
 */
function CellMeta({ cell, coreName }: { cell: TenantCell; coreName?: string }) {
  const parts: ReactNode[] = [];
  if (cell.cluster && coreName !== undefined && cell.cluster !== coreName) {
    parts.push(
      <span key="member" className={styles.memberChip}>
        member cluster {cell.cluster}
      </span>,
    );
  }
  if (cell.otherTenantCount !== undefined) {
    const n = cell.otherTenantCount;
    parts.push(`${n} other tenant${n === 1 ? "" : "s"}`);
  }
  if (cell.freeSlots !== undefined) {
    const n = cell.freeSlots;
    parts.push(`${n} free slot${n === 1 ? "" : "s"}`);
  }
  if (cell.warning) {
    parts.push(
      <span key="warning" className={styles.cellWarn} title={cell.warning.reason}>
        {cell.warning.message}
      </span>,
    );
  }
  if (cell.canOpenCell && cell.cluster && cell.namespace && cell.cell) {
    parts.push(
      <Link key="open" to={`${controllerRoute(cell.cluster, cell.namespace, cell.cell)}?tab=cell`}>
        Open cell
      </Link>,
    );
  }
  if (parts.length === 0) return null;
  return (
    <span className={styles.cellMeta} data-testid="tenant-cell-meta">
      {parts.map((part, i) => (
        <Fragment key={i}>
          {i > 0 && " · "}
          {part}
        </Fragment>
      ))}
    </span>
  );
}

/**
 * RunningRow renders one build of Running now. The stage names the run's stage
 * in progress. A run that has started no stage reads "Starting", and a run that
 * has not started reads "Queued".
 */
function RunningRow({ tenant, folder, run }: { tenant: string; folder: string; run: RunningRun }) {
  const started = run.startedAt ?? run.queuedAt;
  const elapsedMs = started ? Date.now() - Date.parse(started) : 0;
  const pct = run.typicalDurationMs
    ? Math.max(0, Math.min(100, (elapsedMs / run.typicalDurationMs) * 100))
    : 0;
  return (
    <li>
      <Link to={runHref(tenant, run.jobPath, run.runId)} className={styles.run}>
        <span className={styles.runMain}>
          <span className={styles.runHead}>
            <span className={styles.runJob}>{relativeJob(folder, run.jobPath)}</span>
            <span className={styles.runBuild}>{run.buildNumber ? `#${run.buildNumber}` : "Queued"}</span>
          </span>
          {run.changeSummary && <span className={styles.runCommitMsg}>{run.changeSummary}</span>}
        </span>
        <span className={styles.runMain}>
          <span className={styles.runStage}>{run.currentStage ?? (run.startedAt ? "Starting" : "Queued")}</span>
          <span className={styles.runMeta}>
            <span>{run.branch ?? "—"}</span>
            <span>{run.scmRevision ? run.scmRevision.slice(0, 7) : "—"}</span>
          </span>
        </span>
        <span className={styles.runMain}>
          <span className={styles.progressTrack}>
            <span className={styles.progressFill} style={{ width: `${pct}%` }} />
          </span>
          <span className={styles.runTimes}>
            <span>{started ? age(started) : "queued"}</span>
            <span>usual {formatDuration(run.typicalDurationMs)}</span>
          </span>
        </span>
      </Link>
    </li>
  );
}

/**
 * RunnerRow renders one external runner's inventory row. It never reads
 * status.token: the dashboard is not a place a door credential appears
 * (design D12). C9 owns the Jenkins UI block, so this row carries no
 * Jenkins link.
 */
function RunnerRow({ item }: { item: RunnerEntry }) {
  const labels = item.spec.labels ?? [];
  return (
    <tr>
      <td className={styles.nameCell}>{item.name}</td>
      <td>{item.spec.launcher}</td>
      <td>{labels.length > 0 ? labels.join(", ") : <span className={styles.dim}>—</span>}</td>
      <td>{item.status.cell || <span className={styles.dim}>—</span>}</td>
      <td>
        <span className={item.status.connected ? styles.connectedYes : styles.connectedNo}>
          {item.status.connected ? "Connected" : "Not connected"}
        </span>
      </td>
      <td>{item.status.lastSeen ? age(item.status.lastSeen) : <span className={styles.dim}>—</span>}</td>
    </tr>
  );
}

/**
 * LockRow renders one lock. A held or a releasing row names its own run. A
 * waiting row names the row of the same lock name that holds the lock, and
 * the page groups that row from the list it already holds. When this list
 * carries no holder row, the row states that the lock is held elsewhere.
 * The row shows no queue position, because no read answers one.
 */
function LockRow({ items, row }: { items: FleetLock[]; row: FleetLock }) {
  const waiting = row.state === "waiting";
  const holder = waiting ? holderOf(items, row) : holdsLock(row) ? row : undefined;
  const since = waiting ? row.waitingSince : row.acquiredAt;
  return (
    <tr>
      <td className={styles.nameCell}>{row.name}</td>
      <td>{row.state}</td>
      <td>
        {holder ? (
          <HolderRun row={holder} />
        ) : waiting ? (
          <span className={styles.dim}>held elsewhere</span>
        ) : (
          <span className={styles.dim}>—</span>
        )}
      </td>
      <td className={styles.lockSince}>
        {since ? age(since) : <span className={styles.dim}>—</span>}
      </td>
    </tr>
  );
}

/**
 * HolderRun names the run that holds a lock. The cell links to the run
 * when the response carries a runLink. A lock the caller cannot read
 * states its job path as plain text.
 */
function HolderRun({ row }: { row: FleetLock }) {
  if (!row.runLink) return <span className={styles.lockJob}>{breakablePath(row.jobPath)}</span>;
  return (
    <Link to={row.runLink} className={styles.lockJob}>
      {breakablePath(row.jobPath)}
    </Link>
  );
}

export default function TenantHome() {
  const { tenant } = useParams<{ tenant: string }>();
  const [searchParams, setSearchParams] = useSearchParams();
  const queryClient = useQueryClient();
  const { data, isLoading, error, refetch } = useQuery({
    queryKey: ["pipelines", tenant],
    queryFn: () => listPipelines(tenant!),
    enabled: !!tenant,
    // A Tenant that waits for its first cell answers Not found until the
    // operator places it. The read then polls, so the page fills in alone.
    refetchInterval: (query) => {
      const notFound = query.state.error instanceof ApiError && query.state.error.status === 404;
      const probe = queryClient.getQueryData<TenantEntry>(["pipelines-tenant-probe", tenant]);
      return notFound && probe?.pipelines ? 30_000 : false;
    },
  });

  // The main read answers Not found for a Tenant with no placed cell and for a
  // Tenant the caller cannot read. The Tenant read tells the two apart.
  const mainReady = !!tenant && data !== undefined;
  const mainNotFound = !!tenant && data === undefined && error instanceof ApiError && error.status === 404;
  const tenantProbe = useQuery({
    queryKey: ["pipelines-tenant-probe", tenant],
    queryFn: () => getTenant(tenant!),
    enabled: mainNotFound,
    retry: false,
  });
  const waiting = mainNotFound && !!tenantProbe.data?.pipelines;

  // The tenant's stream carries every run and every lock of every tenant of
  // that tenant. It opens only after the main read succeeds.
  const { lastEvent, readyState } = useEventStream<RunNotification>(
    mainReady ? tenantRunStreamUrl(tenant!) : null,
    mainReady ? `pipelines:${tenant}` : null,
    ["run", "stage", "lock"],
  );

  // One window drives both reads: a run frame and a stage frame change a
  // tile, and a lock frame changes a lock row. The page reads its own
  // lists and it renders no payload field.
  const refreshReads = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: ["pipelines", tenant] });
    void queryClient.invalidateQueries({ queryKey: ["fleet-locks", tenant] });
  }, [queryClient, tenant]);

  // The run-event effect reads the refresher through this ref, so it runs
  // for one frame only and never replays a frame a tenant change leaves
  // behind.
  const refreshReadsRef = useRef(refreshReads);
  refreshReadsRef.current = refreshReads;

  // A reconnect reads both lists again, because the stream replays
  // nothing.
  useEffect(() => {
    if (readyState === "open") refreshReads();
  }, [readyState, refreshReads]);

  const lastRunEventAtRef = useRef(0);
  const windowTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  // A new tenant starts a new window, and it cancels the timer the old tenant
  // armed. An unmount cancels too, so no read lands on a page that has
  // left.
  useEffect(() => {
    lastRunEventAtRef.current = 0;
    return () => {
      if (windowTimerRef.current !== null) {
        clearTimeout(windowTimerRef.current);
        windowTimerRef.current = null;
      }
    };
  }, [tenant]);
  useEffect(() => {
    // A run frame and a stage frame both change a running row, and a run's first
    // stage row can land after the frame that started the run. A lock
    // frame changes a lock row. The page reads its lists once per window: a
    // frame outside the window reads at once, and a frame inside it arms
    // one timer that reads when the window ends, so no frame is lost.
    if (lastEvent?.type !== "run" && lastEvent?.type !== "stage" && lastEvent?.type !== "lock") {
      return;
    }
    const now = Date.now();
    const waitMs = RUN_EVENT_WINDOW_MS - (now - lastRunEventAtRef.current);
    if (waitMs <= 0) {
      // A window timer can still be pending here when it fires late, and
      // the read below covers the window it armed. Clear it first, so two
      // reads never land inside one window.
      if (windowTimerRef.current !== null) {
        clearTimeout(windowTimerRef.current);
        windowTimerRef.current = null;
      }
      lastRunEventAtRef.current = now;
      refreshReadsRef.current();
      return;
    }
    if (windowTimerRef.current !== null) return;
    windowTimerRef.current = setTimeout(() => {
      windowTimerRef.current = null;
      lastRunEventAtRef.current = Date.now();
      refreshReadsRef.current();
    }, waitMs);
  }, [lastEvent]);

  // The server answers an empty list to a reader without this right, so the page
  // would say that the tenant has no runner.
  const { data: permissions } = usePermissions();
  const canRunners = canDoGlobal(permissions, "runners", "read");
  const runnersQuery = useQuery({
    queryKey: ["runners", tenant],
    queryFn: () => listRunners(tenant!),
    enabled: mainReady && canRunners,
  });
  // The tenant stream carries a lock frame for this tenant's own locks only.
  // A lock under this tenant's prefix that another tenant's run holds
  // publishes on the holder's subject, so the card also polls on the cells
  // cadence.
  const locksQuery = useQuery({
    queryKey: ["fleet-locks", tenant],
    queryFn: () => listFleetLocks(tenant!),
    enabled: mainReady,
    refetchInterval: 15_000,
  });
  // This call shares its query key with TenantCellCard's own call, so React
  // Query dedupes the two into one request. A waiting Tenant reads it too,
  // because the pill names the state the Tenant waits in.
  const cellQuery = useQuery({
    queryKey: ["tenant-cell", tenant],
    queryFn: () => getTenantCell(tenant!),
    enabled: mainReady || waiting,
    refetchInterval: 30_000,
  });
  const [cellOpen, setCellOpen] = useState(false);
  const { data: clusters } = useClusters();
  const core = coreOf(clusters);

  const tree = useMemo(
    () => buildJobTree(data?.items ?? [], data?.runningNow ?? [], data?.tenantFolder ?? ""),
    [data],
  );

  // A URL that carries at least one "open" parameter, an empty one
  // included, names the whole fold set. Only a URL carrying none at all
  // falls back to the default, so a caller who folds everything writes
  // "?open=" and the page obeys it.
  //
  // The first answer of a tenant decides the default once, so a job that a
  // later read adds never closes the folders under the reader.
  const jobCount = tree.reduce((sum, node) => sum + node.jobCount, 0);
  const foldRef = useRef<{ tenant?: string; closed: boolean } | null>(null);
  if (data && foldRef.current?.tenant !== tenant) {
    foldRef.current = { tenant, closed: jobCount > MANY_JOBS };
  }
  const openLevels = foldRef.current?.closed ? 0 : DEFAULT_OPEN_LEVELS;
  const openPaths = useMemo(() => {
    if (searchParams.has("open")) {
      return new Set(searchParams.getAll("open").filter((value) => value !== ""));
    }
    return new Set(defaultOpenPaths(tree, openLevels));
  }, [searchParams, tree, openLevels]);

  const rows = useMemo(() => visibleRows(tree, openPaths), [tree, openPaths]);
  const assistant = useAssistant();
  // The proposal card shows on a placed pipelines tenant with no job, to a
  // writer, when the assistant is available.
  const showPropose =
    rows.length === 0 && data?.tenantFolder === tenant && assistant.available &&
    canAccessTenantPipeline(permissions, tenant!, "write", "");

  const lockItems = useMemo(() => locksQuery.data?.items ?? [], [locksQuery.data]);

  // A fold is a view setting, not a navigation step, so it replaces the
  // current history entry. The browser back button then leaves the page
  // instead of stepping through every fold.
  const toggleFold = (path: string, next: boolean) => {
    const paths = new Set(openPaths);
    if (next) {
      paths.add(path);
    } else {
      paths.delete(path);
    }
    const params = new URLSearchParams(searchParams);
    params.delete("open");
    if (paths.size === 0) {
      params.append("open", "");
    } else {
      for (const value of paths) params.append("open", value);
    }
    setSearchParams(params, { replace: true });
  };

  const secretsFeature = useFeatures().secretsEngine;
  const secrets = useTenantSecrets(tenant!, data?.tenantFolder);
  const tasks = useTenantTasks(tenant!);

  useDocumentTitle(tenant ? tenantTitle(tenant) : null);

  if (isLoading) {
    return (
      <div className={styles.page}>
        <div className={styles.loading}>Loading pipelines…</div>
      </div>
    );
  }

  if (error instanceof ApiError && error.status === 403) return <ForbiddenPage />;
  if (isRecordStoreUnreachable(error)) return <RecordStoreUnreachablePage onRetry={() => void refetch()} />;
  if (error instanceof ApiError && error.status === 503) return <RecordStoreDisabledPage />;

  // The page head and the cell disclosure are the same on every branch that
  // names a Tenant, so both come from one element.
  const pageHead = (
    <div className={styles.pageHead}>
      <h1 className={styles.pageTitle}>{tenant}</h1>
      {data?.retention && (
        <div className={styles.retention} data-testid="tenant-retention">
          Build history kept {plural(data.retention.effectiveDays, "day", "days")}
          {data.retention.tenantDays !== undefined &&
            data.retention.tenantDays < data.retention.storeDays &&
            ` (store limit ${plural(data.retention.storeDays, "day", "days")})`}
          {data.retention.jobs.length > 0 && (
            <ul className={styles.retentionJobs}>
              {data.retention.jobs.map((rule) => (
                <li key={rule.job}>
                  {rule.job}: {plural(rule.effectiveDays, "day", "days")}
                </li>
              ))}
            </ul>
          )}
        </div>
      )}
      {/* A failed refetch keeps the last data, so the isError test hides
          the pill then, as TenantCellCard hides its own card. */}
      {cellQuery.data && !cellQuery.isError && cellQuery.data.state !== "notCellHosted" && (
        <div className={styles.cellRow}>
          <button
            type="button"
            className={pillClassName(cellQuery.data.state)}
            aria-expanded={cellOpen}
            aria-controls="tenant-cell-disclosure"
            onClick={() => setCellOpen((v) => !v)}
          >
            {CELL_STATE_LABELS[cellQuery.data.state]}
            {cellQuery.data.cell ? ` · ${cellQuery.data.cell}` : ""}
          </button>
          {cellQuery.data.state !== "unplaced" && <CellMeta cell={cellQuery.data} coreName={core?.name} />}
        </div>
      )}
      <TenantAgentLink tenant={tenant!} className={styles.agentLink} />
    </div>
  );

  // The card stays mounted while the disclosure is closed, so its own
  // 30 second read keeps running underneath.
  const cellDisclosure = (
    <div id="tenant-cell-disclosure" className={styles.cellDisclosure} hidden={!cellOpen}>
      <TenantCellCard tenant={tenant!} />
      <TenantAgentCard tenant={tenant!} />
    </div>
  );

  // A failed read keeps the last data of React Query. The tab then says that the
  // read failed, so its count and its problems leave the page too. The same is true
  // for a part whose tab the page no longer shows.
  const folder = data?.tenantFolder ?? "";
  const secretsView = !secrets.on || secrets.query.isError ? undefined : secrets.query.data;
  const locks = locksQuery.isError ? undefined : locksQuery.data?.items;
  const runners = !canRunners || runnersQuery.isError ? undefined : runnersQuery.data;
  const found = {
    secrets: secretProblems(secretsView, folder),
    tasks: taskProblems(tasks.items ?? []),
    runners: runnerProblems(runners ?? []),
    locks: lockProblems(locks ?? [], folder, locksQuery.dataUpdatedAt),
  };
  const problems = [
    ...placementProblems(cellQuery.isError ? undefined : cellQuery.data),
    ...found.secrets, ...found.tasks, ...found.runners, ...found.locks,
  ];

  const tabs = [
    countedTab({ id: "pipelines", label: "Pipelines", count: data && jobCount, noun: ["job", "jobs"] }),
    ...(tasks.on
      ? [countedTab({
          id: "tasks", label: "Agent tasks", count: tasks.items?.length, noun: ["task", "tasks"],
          problems: found.tasks.length, failed: tasks.failed,
        })]
      : []),
    // A Tenant that waits for a cell keeps the tab, so the row does not change when the cell comes.
    ...(secrets.on || (waiting && secretsFeature)
      ? [countedTab({
          id: "secrets", label: "Secrets", noun: ["credential", "credentials"],
          count: secretsView && credentialsKnown(secretsView) ? secretsView.credentials.length : undefined,
          problems: secretsView && groupSecrets(secretsView).count, failed: secrets.query.isError,
        })]
      : []),
    countedTab({
      id: "locks", label: "Locks", count: locks && new Set(locks.map((row) => row.name)).size, noun: ["lock", "locks"],
      problems: found.locks.length, failed: locksQuery.isError,
    }),
    ...(canRunners
      ? [countedTab({
          id: "runners", label: "Runners", count: runners?.length, noun: ["runner", "runners"],
          problems: found.runners.length, failed: runnersQuery.isError,
        })]
      : []),
  ];
  // An address can name a tab that this tenant does not show. The page then shows
  // the first tab and leaves the address, because a slow read can still add the tab.
  const asked = searchParams.get("tab");
  const activeTab = (tabs.some((t) => t.id === asked) ? asked : "pipelines") as HomeTab;
  const selectTab = (id: string) => {
    setSearchParams((prev) => {
      const next = new URLSearchParams(prev);
      next.set("tab", id);
      return next;
    });
  };
  const tabHref = (id: HomeTab) => {
    const next = new URLSearchParams(searchParams);
    next.set("tab", id);
    return `?${next.toString()}`;
  };

  /** frame puts the panel of the active tab below the parts that each tab shares. */
  const frame = (panel: ReactNode) => (
    <div className={styles.page}>
      {pageHead}
      {cellDisclosure}
      <NeedsAttention
        problems={problems}
        tabHref={tabHref}
        onOpen={(id) => document.getElementById(tabDomId(TABS_ID, id))?.focus()}
      />
      <Tabs tabs={tabs} activeTab={activeTab} onSelect={selectTab} idBase={TABS_ID} ariaLabel="Parts of the tenant" />
      <div {...tabPanelProps(TABS_ID, activeTab)} className={styles.panel}>{panel}</div>
    </div>
  );

  if (mainNotFound) {
    if (tenantProbe.isLoading) {
      return (
        <div className={styles.page}>
          <div className={styles.loading}>Loading pipelines…</div>
        </div>
      );
    }
    if (waiting) {
      return frame(
        activeTab === "tasks" ? (
          <TenantTasksCard tenant={tenant!} />
        ) : (
          <SectionCard title={PART_TITLES[activeTab]}>
            <div className={styles.empty}>
              <div>This tenant has no cell yet.</div>
              <div className={styles.emptyNote}>
                Select the status above for the reason.
              </div>
            </div>
          </SectionCard>
        ),
      );
    }
    // The Tenant read answers only to a caller who can read the Tenant, so a
    // Tenant with no pipelines shows its own page only to that caller.
    if (tenantProbe.data) return <NoPipelinesPage />;
    return <NotFoundPage />;
  }

  if (error) return <GenericErrorPage />;
  if (!data) return <NotFoundPage />;

  const pipelinesPanel = (
    <>
      <SectionCard title="Running now">
        {data.truncated && (
          <p className={styles.truncatedNote}>
            Some running builds are not listed.
          </p>
        )}
        {data.runningNow.length === 0 ? (
          <div className={styles.emptyLine}>Nothing is running.</div>
        ) : (
          <ul className={styles.runs}>
            {data.runningNow.map((run) => (
              <RunningRow key={run.runId} tenant={tenant!} folder={folder} run={run} />
            ))}
          </ul>
        )}
      </SectionCard>

      {/* The proposal card is a peer of the other cards, so no card holds it. */}
      {showPropose && <ProposePipelineCard tenant={tenant!} />}
      <SectionCard title="Pipelines">
        {rows.length === 0 ? (
          <div className={styles.empty}>
            <div>No pipelines yet.</div>
            <div className={styles.emptyNote}>This list shows only the jobs your access covers.</div>
          </div>
        ) : (
          <div className={styles.tableScroll}>
            <table className={styles.jobsTable}>
              <thead>
                <tr>
                  <th>Pipeline</th>
                  <th>Health</th>
                  <th>Last build</th>
                  <th>Branch</th>
                  <th>Duration, last 8</th>
                  <th>Queue wait</th>
                  <th>When</th>
                </tr>
              </thead>
              <tbody>
                <JobTree
                  tenant={tenant!}
                  folder={folder}
                  rows={rows}
                  openPaths={openPaths}
                  onToggle={toggleFold}
                />
              </tbody>
            </table>
          </div>
        )}
      </SectionCard>
    </>
  );

  const locksPanel = (
    <SectionCard title="Locks">
      {locksQuery.isLoading ? (
        <div className={styles.emptyLine}>Loading locks…</div>
      ) : isRecordStoreUnreachable(locksQuery.error) ? (
        <div className={styles.emptyLine}>
          The build record store did not answer.{" "}
          <Button size="sm" variant="ghost" onClick={() => void locksQuery.refetch()}>
            Retry
          </Button>
        </div>
      ) : locksQuery.isError ? (
        <div className={styles.emptyLine}>Unable to load locks.</div>
      ) : lockItems.length === 0 ? (
        <div className={styles.emptyLine}>The tenant holds no lock and waits on none.</div>
      ) : (
        <div className={styles.tableScroll}>
          <table className={styles.table}>
            <thead>
              <tr>
                <th>Lock</th>
                <th>State</th>
                <th>Holder</th>
                <th>Since</th>
              </tr>
            </thead>
            <tbody>
              {lockItems.map((row) => (
                <LockRow key={`${row.name}/${row.runId}`} items={lockItems} row={row} />
              ))}
            </tbody>
          </table>
        </div>
      )}
    </SectionCard>
  );

  const runnersPanel = (
    <SectionCard title="Runners">
      {runnersQuery.isLoading ? (
        <div className={styles.emptyLine}>Loading runners…</div>
      ) : runnersQuery.isError ? (
        <div className={styles.emptyLine}>Unable to load runners.</div>
      ) : !runnersQuery.data || runnersQuery.data.length === 0 ? (
        <div className={styles.emptyLine}>No runners. An operator registers a Runner for this tenant.</div>
      ) : (
        <div className={styles.tableScroll}>
          <table className={styles.table}>
            <thead>
              <tr>
                <th>Name</th>
                <th>Launcher</th>
                <th>Labels</th>
                <th>Cell</th>
                <th>Connected</th>
                <th>Last seen</th>
              </tr>
            </thead>
            <tbody>
              {runnersQuery.data.map((item) => (
                <RunnerRow key={item.name} item={item} />
              ))}
            </tbody>
          </table>
        </div>
      )}
    </SectionCard>
  );

  const panels: Record<HomeTab, ReactNode> = {
    pipelines: pipelinesPanel,
    tasks: <TenantTasksCard tenant={tenant!} />,
    secrets: <SecretsTab query={secrets.query} tenant={tenant!} tenantFolder={folder} />,
    locks: locksPanel,
    runners: runnersPanel,
  };
  return frame(panels[activeTab]);
}
