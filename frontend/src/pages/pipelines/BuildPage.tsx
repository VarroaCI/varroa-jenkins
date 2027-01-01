import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Link, useLocation, useNavigate, useNavigationType, useParams, useSearchParams } from "react-router-dom";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { ChevronLeft, ChevronRight, Keyboard, Repeat, RotateCcw, StepForward, XCircle } from "lucide-react";
import {
  abortRunInput,
  cancelRun,
  getRun,
  getRunRestart,
  getRunScript,
  listRunArtifacts,
  listRunChanges,
  listRuns,
  listRunTests,
  proceedRunInput,
  rerunRun,
  runLogUrl,
  tenantRunStreamUrl,
  downloadRunArtifact,
} from "../../api/client";
import { ApiError, isRecordStoreUnreachable } from "../../hooks/useApi";
import { useEventStream, type SSEEvent } from "../../hooks/useEventStream";
import { useFrameQueue } from "../../hooks/useFrameQueue";
import { canAccessTenantPipeline, usePermissions } from "../../hooks/usePermissions";
import { useToast } from "../../components/Toast";
import { Button } from "../../components/Button";
import { Card } from "../../components/Card";
import { plural } from "../../lib/plural";
import { Tabs, tabDomId, tabPanelProps } from "../../components/Tabs";
import { ForbiddenPage, GenericErrorPage, RecordStoreUnreachablePage, RecoveryState } from "../../components/RecoveryState";
import { rerunRefusalText } from "../../components/runs/rerunRefusal";
import type {
  RunAgentTask,
  RunCommandRefusal,
  RunDetail,
  RunLogEndEvent,
  RunLogGapEvent,
  RunLogLineEvent,
  RunLogLiveEvent,
  RunLogMetaEvent,
  RunLogStageEvent,
  RunNotification,
  RunStage,
} from "../../types";
import { RunMetadata } from "./RunMetadata";
import { JOB_SEGMENT, pathSegment, stripTenantFolder, testCaseHref, type TestCaseLinkState } from "./jobPath";
import { buildTitle, notStartedTitle, relativeJob } from "./pageTitles";
import JobBreadcrumbs from "./JobBreadcrumbs";
import { ShortcutLegend } from "./ShortcutLegend";
import { useDocumentTitle } from "../../hooks/useDocumentTitle";
import { formatDuration } from "./JobTree";
import { breakablePath } from "./breakablePath";
import { waitCountText } from "./runMeta";
import { groupTestCases } from "./testCaseGroups";
import { StageBar, StageFrame } from "./StageFrame";
import { PipelineCard, type PipelineCardHandle } from "./PipelineCard";
import { ApprovalBar } from "./ApprovalBar";
import { TaskControlConfirm } from "./TaskControlConfirm";
import { decideTaskApproval, isTaskRunKey, RUN_REFRESH_MS } from "./agentTaskRuns";
import { isLiveTask, stillRunning, taskName, waitsForPerson } from "./runTasks";
import { showsApproval, useReadTaskApprovals, useTaskApprovals, type TaskApproval } from "./useTaskApprovals";
import {
  permalinkLine,
  RunLogViewer,
  showsFirstError,
  stageFragment,
  type RunLogViewerHandle,
  type StageJump,
} from "./RunLogViewer";
import { PendingInputCard } from "./PendingInputCard";
import { ReplayDrawer } from "./ReplayDrawer";
import { RestartDrawer } from "./RestartDrawer";
import { RunLinksCard } from "./RunLinksCard";
import { QualityCard } from "./QualityCard";
import { NotesCard } from "./NotesCard";
import { DismissedLine } from "./DismissedLine";
import { useAssistant } from "../../components/assistant/AssistantProvider";
import { TargetApprovalsCard } from "../../components/assistant/TargetApprovalsCard";
import { useOptionalAuth } from "../../context/AuthContext";
import {
  DUPLICATE_RUN_NOTE,
  isTerminalRunStatus,
  runGlyph,
  runGlyphLabel,
  runTone,
  type RunTone,
} from "../../components/runs/runGlyph";
import styles from "./BuildPage.module.css";

/** The frames the run log stream carries. */
type RunLogFrame =
  | RunLogMetaEvent
  | RunLogStageEvent
  | RunLogLineEvent
  | RunLogGapEvent
  | RunLogLiveEvent
  | RunLogEndEvent;

type RunPageStatus =
  | "loading"
  | "found"
  | "forbidden"
  | "recordStoreOff"
  | "recordStoreUnreachable"
  | "error"
  | "requested"
  | "notStarted"
  | "notFoundPolling"
  | "notFoundSettled"
  | "gone";

// The tenant run stream frames that change the run record.
const RUN_STREAM_EVENTS = ["run", "stage", "lock", "input", "wait", "task"];
const POLL_MS = 3000;
// The page reads its pending approvals at the same interval.
const LATE_TASKS_POLL_MS = 3 * RUN_REFRESH_MS;
const REQUESTED_TIMEOUT_MS = 60_000;
const COLD_LOAD_TIMEOUT_MS = 30_000;

// A stable identity for a run with no stage list yet. The stage tree's reset
// effect keys on the stages prop's identity; a fresh array literal on
// every render would re-run that effect on every render and wipe the
// stages it merged from live "stage" events.
const EMPTY_STAGES: RunStage[] = [];
const NO_TASKS: RunAgentTask[] = [];

/** The reads of one run record. A new run gets a new value, so a late answer of another run finds no owner. */
interface RunReads {
  active: Promise<void> | null;
  again: boolean;
}
const noReads = (): RunReads => ({ active: null, again: false });

// interruptedText is the first sentence of the interrupted banner. A
// cell-lost or cell-rolled run can carry the cause word of the pod delete,
// which follows the reason in parentheses.
function interruptedText(run: RunDetail): string {
  if (!run.interruptedReason) return "Interrupted: reason not available.";
  const detail = run.interruptedDetail ? ` (${run.interruptedDetail})` : "";
  return `Interrupted: ${run.interruptedReason}${detail}.`;
}

// One sentence per reason code the record store carries. The set is
// complete, and the fallback covers a code a newer recorder adds.
const TRIGGER_REASON_SENTENCES: Record<string, string> = {
  JOB_NOT_FOUND: "The job does not exist on the controller.",
  JOB_NOT_BUILDABLE: "The job cannot start a build.",
  TRIGGER_REJECTED: "The controller refused the trigger.",
  TRIGGER_UNREACHABLE: "The trigger did not reach the controller's Jenkins.",
  CLAIM_EXPIRED: "The build did not get a build number in time.",
  CLAIM_ABANDONED: "The build got a build number, but it did not start in time.",
  FENCED: "The controller that received the trigger no longer hosts this tenant.",
  CROSS_TENANT: "Another tenant may not start this job.",
  INVALID_KEY: "The build request was not valid.",
  THROTTLED: "The record store refused the build because of a limit.",
  NOT_HOME: "The job moved to another cell before the build started.",
};
const TRIGGER_REASON_FALLBACK = "The controller refused the trigger.";

const REFUSED_COMMAND_LABELS: Record<RunCommandRefusal["command"], string> = {
  cancel: "Cancel",
  proceed_input: "Input proceed",
  abort_input: "Input abort",
};

/** The one-line text of a refused cancel or input answer. */
function describeCommandRefusal(r: RunCommandRefusal): string {
  let text = `${REFUSED_COMMAND_LABELS[r.command] ?? r.command} refused`;
  if (r.httpStatus) text += ` (HTTP ${r.httpStatus})`;
  if (r.actor) text += ` by ${r.actor}`;
  text += ` at ${new Date(r.refusedAt).toLocaleString()}`;
  return r.error ? `${text}: ${r.error}` : `${text}.`;
}

/**
 * Reads the run record, and polls it while the record can still change. A
 * record that does not exist yet keeps the pre-record poll under one of two
 * windows: a run this browser session just requested polls for 60 seconds
 * before it reports "not started", and a cold load of an unknown run polls
 * for 30 seconds and then settles on "not found". A record that exists
 * polls every 3 seconds only while the stream is not open and the record is
 * not final. A record that the page had and that is gone stops the poll.
 *
 * An open stream can lose a frame. Nothing repairs that loss on the page of an
 * ended build, so a slow poll runs there while a started task run still runs.
 *
 * At most one read is in flight. A trigger that arrives during a read starts one
 * more read after it. The shown state thus comes from a read that started after
 * the last trigger.
 */
function useRunRecord(runId: string | undefined, requested: boolean, streamOpen: boolean) {
  const [run, setRun] = useState<RunDetail | null>(null);
  const [status, setStatus] = useState<RunPageStatus>(requested ? "requested" : "loading");
  const startRef = useRef(Date.now());
  const settledRef = useRef(false);
  // The interval outlives the render that created it, so it reads the
  // record and the stream state through refs.
  const runRef = useRef<RunDetail | null>(null);
  const hadRecordRef = useRef(false);
  const streamOpenRef = useRef(streamOpen);
  streamOpenRef.current = streamOpen;
  const readsRef = useRef(noReads());

  const refetch = useCallback((): Promise<void> => {
    if (!runId) return Promise.resolve();
    const reads = readsRef.current;
    if (reads.active) {
      reads.again = true;
      return reads.active;
    }

    // Both show functions answer true when the pre-record poll is over.
    const showRecord = (r: RunDetail): boolean => {
      runRef.current = r;
      hadRecordRef.current = true;
      setRun(r);
      setStatus("found");
      return true;
    };
    const showError = (e: unknown): boolean => {
      if (e instanceof ApiError && e.status === 404) {
        if (hadRecordRef.current) {
          runRef.current = null;
          setStatus("gone");
          return true;
        }
        const elapsed = Date.now() - startRef.current;
        if (requested) {
          setStatus(elapsed >= REQUESTED_TIMEOUT_MS ? "notStarted" : "requested");
          return false;
        }
        const settled = elapsed >= COLD_LOAD_TIMEOUT_MS;
        setStatus(settled ? "notFoundSettled" : "notFoundPolling");
        return settled;
      }
      if (e instanceof ApiError && e.status === 403) setStatus("forbidden");
      else if (isRecordStoreUnreachable(e)) setStatus("recordStoreUnreachable");
      else if (e instanceof ApiError && e.status === 503) setStatus("recordStoreOff");
      else setStatus("error");
      return true;
    };

    const readAll = async () => {
      do {
        reads.again = false;
        try {
          const r = await getRun(runId);
          if (readsRef.current !== reads) return;
          settledRef.current = showRecord(r);
        } catch (e) {
          if (readsRef.current !== reads) return;
          settledRef.current = showError(e);
        }
      } while (reads.again);
      reads.active = null;
    };
    reads.active = readAll();
    return reads.active;
  }, [runId, requested]);

  useEffect(() => {
    if (!runId) return;
    settledRef.current = false;
    runRef.current = null;
    hadRecordRef.current = false;
    startRef.current = Date.now();
    setRun(null);
    setStatus(requested ? "requested" : "loading");

    void refetch();
    const interval = setInterval(() => {
      // A record that does not exist yet keeps the pre-record poll, whatever
      // the stream state. A record that exists polls only while the stream
      // is not open and the record is not final.
      const current = runRef.current;
      // A queued run keeps polling while the stream is open, because a cap
      // wait writes no run notification.
      const streamCovers = streamOpenRef.current && current?.status !== "QUEUED";
      if (settledRef.current && (!current || streamCovers || isFinal(current))) return;
      void refetch();
    }, POLL_MS);
    return () => {
      readsRef.current = noReads();
      clearInterval(interval);
    };
  }, [runId, requested, refetch]);

  // The interval above covers a stream that is not open.
  const slowPoll = streamOpen && status !== "gone" && run !== null && lateTaskCount(run) > 0;
  useEffect(() => {
    if (!slowPoll) return;
    const interval = setInterval(() => void refetch(), LATE_TASKS_POLL_MS);
    return () => clearInterval(interval);
  }, [slowPoll, refetch]);

  return { run, status, refetch };
}

/**
 * describeRunState names the header pill. The label and the tone come from
 * the status mark of the run, so a DUPLICATE run with a stored result still
 * reads Duplicate. A state with no mark shows its raw result or status.
 */
function describeRunState(run: RunDetail): { label: string; tone: RunTone } {
  if (run.status === "RUNNING" && waitsForPerson(run.agentTasks ?? NO_TASKS)) {
    return { label: "Waiting for approval", tone: "warn" };
  }
  const glyph = runGlyph({
    status: run.status,
    result: run.result,
    pendingInput: run.status === "RUNNING" && !!run.inputs?.length,
  });
  if (glyph === "other") {
    return { label: run.status === "COMPLETED" ? (run.result ?? "Completed") : run.status, tone: "idle" };
  }
  return { label: runGlyphLabel(glyph), tone: runTone(glyph) };
}

/** isNotStarted is true for a run whose trigger failed, so no build exists. */
function isNotStarted(run: RunDetail): boolean {
  return runGlyph({ status: run.status, result: run.result }) === "notStarted";
}

/**
 * isCancelledBeforeStart is true for a run that a cancel ended in the queue.
 * Such a run is aborted and holds no build number and no start time. A real
 * build can hold a null build number after a number conflict, but it always
 * holds a start time.
 */
function isCancelledBeforeStart(run: RunDetail): boolean {
  return (
    runGlyph({ status: run.status, result: run.result }) === "aborted" && run.buildNumber == null && !run.startedAt
  );
}

function isTerminal(run: RunDetail): boolean {
  return isTerminalRunStatus(run.status);
}

/** isFinal is true for a record that no longer changes. A task run can outlive its build. */
function isFinal(run: RunDetail): boolean {
  return isTerminal(run) && !run.agentTasks?.some(isLiveTask);
}

/** lateTaskCount counts the started task runs that an ended build left and that still run. */
function lateTaskCount(run: RunDetail): number {
  return isTerminal(run) ? stillRunning(run.agentTasks ?? NO_TASKS) : 0;
}

function isPaletteOpen(): boolean {
  return !!document.querySelector('[role="dialog"][aria-label="Global search"]');
}

type TabId = "log" | "artifacts" | "tests" | "changes";
const TAB_IDS = ["log", "artifacts", "tests", "changes"] as const;

function isTabId(v: string | null): v is TabId {
  return v !== null && (TAB_IDS as readonly string[]).includes(v);
}

export function testsSummary(t?: { total: number; failed: number; skipped: number }): string {
  if (!t) return "The run reported no test results.";
  const passed = Math.max(0, t.total - t.failed - t.skipped);
  const noun = t.total === 1 ? "test" : "tests";
  return `${t.total} ${noun}: ${t.failed} failed, ${t.skipped} skipped, ${passed} passed`;
}

export default function BuildPage() {
  const { tenant, job: jobParam, run: runId } = useParams<{ tenant: string; job: string; run: string }>();
  const location = useLocation();
  const job = jobParam ? (pathSegment(location.pathname, JOB_SEGMENT) ?? jobParam) : undefined;
  const navigate = useNavigate();
  const navigationType = useNavigationType();
  const [searchParams, setSearchParams] = useSearchParams();
  const { toast } = useToast();
  const requested = !!(location.state as { requested?: boolean } | null)?.requested;

  // The tenant's stream carries every run of the tenant. Each frame kind
  // changes a part of this run's record, so the page reads its own record
  // on a frame of any kind for its run.
  // The queue keeps every stream frame until the drain effect below reads it.
  // The page never reads lastEvent, because lastEvent drops all but the last
  // frame of a burst.
  const { onEvent: onRunEvent, drain: drainRunFrames, tick: runTick } = useFrameQueue<RunNotification>();
  const { readyState: runStreamReady } = useEventStream<RunNotification>(
    tenant ? tenantRunStreamUrl(tenant) : null,
    tenant ? `pipelines:${tenant}` : null,
    RUN_STREAM_EVENTS,
    { onEvent: onRunEvent },
  );
  const streamOpen = runStreamReady === "open";
  const { run, status, refetch } = useRunRecord(runId, requested, streamOpen);

  const agentTasks = run?.agentTasks ?? NO_TASKS;
  const approvals = useTaskApprovals(agentTasks);
  const readApprovals = useReadTaskApprovals();
  const queryClient = useQueryClient();

  const { data: permissions } = usePermissions();
  const folderRelativeJobPath = run ? stripTenantFolder(run.tenantFolder, run.jobPath) : undefined;
  const viewerSubject = useOptionalAuth()?.user?.subject ?? "";
  const assistantSwitchOn = useAssistant().switchOn;
  const canWrite = run ? canAccessTenantPipeline(permissions, run.tenant, "write", folderRelativeJobPath) : false;

  // The log tab keeps every log frame, because the viewer unmounts while
  // another tab is active and one render can cover a whole burst of frames.
  // A ref holds the frames, and a counter tells the viewer how many of them
  // are new. Two readers read these frames, each from its own count, so the page
  // keeps the frames and never drains them.
  const logFramesRef = useRef<SSEEvent<RunLogFrame>[]>([]);
  const [logVersion, setLogVersion] = useState(0);
  const [logEnded, setLogEnded] = useState(false);
  // The first error line of the log, for the Digest card's link. It stays
  // undefined until a meta or an end frame arrives, so a refused log stream
  // shows no link.
  const [firstErrorLine, setFirstErrorLine] = useState<number | undefined>(undefined);
  const logRunId = run?.runId;

  // The `end` frame is the log's last frame, so the page closes the stream on
  // it. A null URL keeps the stream closed, and the hook mints no further
  // ticket, so a finished log never reconnects.
  const logStreamUrl = logRunId && !logEnded ? runLogUrl(logRunId) : null;

  // The byte offset (and line number) of the last log-stream event this
  // browser read. A ref, not state: it must survive a reconnect without
  // itself triggering a render, and useEventStream reads it lazily through
  // resumeLogUrl only when a reconnect happens.
  const logWatermarkRef = useRef<{ from: number; fromLine?: number } | null>(null);
  const resumeLogUrl = useCallback((): string | null => {
    if (!logRunId) return null;
    const watermark = logWatermarkRef.current;
    return runLogUrl(logRunId, watermark ? { from: watermark.from, fromLine: watermark.fromLine } : undefined);
  }, [logRunId]);

  // The hook calls onEvent for every frame, including each frame of a burst
  // that reaches React as one render. The handler keeps the frame, advances
  // the watermark, and closes the stream on the closing frame.
  const onLogFrame = useCallback((frame: SSEEvent<RunLogFrame>) => {
    if (frame.type === "line") {
      const ev = frame.data as RunLogLineEvent;
      // The server resumes at the first line whose start offset is at or
      // after `from`. One byte past this line's start selects the next
      // line, so a reconnect never replays the line already rendered.
      logWatermarkRef.current = { from: ev.off + 1, fromLine: ev.n + 1 };
    }
    // A gap frame leaves the watermark alone. Its offset names lost bytes,
    // and it can lie before the last line or past the bytes the page read.
    // The line watermark already points at the first line not rendered.
    logFramesRef.current.push(frame);
    setLogVersion((v) => v + 1);
    // The end frame closes the stream, so its value replaces the meta value.
    if (frame.type === "meta" || frame.type === "end") {
      setFirstErrorLine((frame.data as RunLogMetaEvent | RunLogEndEvent).firstErrorLine);
    }
    if (frame.type === "end") setLogEnded(true);
  }, []);

  useEventStream<RunLogFrame>(
    logStreamUrl,
    logRunId ? `run:${logRunId}` : null,
    ["meta", "stage", "line", "gap", "live", "end"],
    { resumeUrl: resumeLogUrl, onEvent: onLogFrame },
  );

  // A new run starts a new log, so the frames, the version, the end flag, and
  // the watermark of the run before it go.
  useEffect(() => {
    logFramesRef.current = [];
    logWatermarkRef.current = null;
    setLogVersion(0);
    setLogEnded(false);
    setFirstErrorLine(undefined);
  }, [logRunId]);

  // A stage, run, lock, input, wait, or task frame changes the record, so the page
  // refetches the record on any of them. The page renders the record, never a
  // payload field.
  useEffect(() => {
    const frames = drainRunFrames();
    if (frames.length === 0) return;
    const own = frames.some((ev) => RUN_STREAM_EVENTS.includes(ev.type) && ev.data?.run_id === runId);
    if (own) void refetch();
    if (frames.some((ev) => ev.type === "task" && ev.data?.run_id === runId)) void readApprovals();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [runTick, runId, refetch]);

  // The stream sends no first frame and replays nothing, so an open stream
  // is the page's signal to refetch the record.
  useEffect(() => {
    if (streamOpen) void refetch();
  }, [streamOpen, refetch]);

  const logViewerRef = useRef<RunLogViewerHandle>(null);
  const pipelineRef = useRef<PipelineCardHandle>(null);
  // The stage the log shows. The viewer reports it, and the graph, the list, and
  // the stage bar mark it. The report names its run, because the page keeps the
  // value while another tab hides the viewer.
  const [stageInView, setStageInView] = useState<{ runId: string; stageId: string | null } | null>(null);
  const reportStage = useCallback(
    (stageId: string | null) => {
      if (logRunId) setStageInView({ runId: logRunId, stageId });
    },
    [logRunId],
  );
  // The query parameter is the single source of the active tab, so Back
  // changes the tab. A missing or unknown value shows the Log tab.
  const tabParam = searchParams.get("tab");
  const activeTab: TabId = isTabId(tabParam) ? tabParam : "log";
  const setActiveTab = useCallback(
    (id: TabId) =>
      setSearchParams((prev) => {
        const next = new URLSearchParams(prev);
        next.set("tab", id);
        return next;
      }),
    [setSearchParams],
  );
  // An unknown tab leaves the address. The address of a stage is a stage
  // selection, so it opens the Log tab. The rewrite keeps the fragment and the
  // state, because the page reads the requested flag from the state.
  useEffect(() => {
    const unknown = tabParam !== null && !isTabId(tabParam);
    if (!unknown && (activeTab === "log" || stageFragment(location.hash) === null)) return;
    const next = new URLSearchParams(location.search);
    next.delete("tab");
    navigate({ search: next.toString(), hash: location.hash }, { replace: true, state: location.state });
  }, [tabParam, activeTab, location.search, location.hash, location.state, navigate]);
  // The run whose stage fragment is used up. The first navigation to a stage
  // address scrolls the page one time. No later mount of the viewer does, and
  // no selection on the page does.
  const addressDoneRef = useRef<string | undefined>(undefined);
  const addressDone = useCallback(() => {
    addressDoneRef.current = logRunId;
  }, [logRunId]);
  // A selection from another tab waits here for the viewer that the Log tab mounts.
  const keptStageRef = useRef<string | null>(null);
  const addressStage = stageFragment(location.hash);
  const selectStage = useCallback(
    (stageId: string) => {
      if (addressStage !== null) addressDone();
      if (logViewerRef.current) {
        logViewerRef.current.scrollToStage(stageId);
      } else {
        keptStageRef.current = stageId;
        setActiveTab("log");
      }
    },
    [addressStage, addressDone, setActiveTab],
  );
  useEffect(() => {
    if (activeTab === "log") keptStageRef.current = null;
  }, [activeTab]);
  const openingJump: StageJump | null =
    keptStageRef.current !== null
      ? { stageId: keptStageRef.current, page: false }
      : addressStage !== null
        ? { stageId: addressStage, page: addressDoneRef.current !== logRunId }
        : null;
  // The viewer reads the fragment only when it mounts. A navigation to a
  // fragment while the viewer is mounted reaches it through its handle.
  // The key changes on every navigation, so a repeated link jumps again.
  const viewerWasMountedRef = useRef(false);
  useEffect(() => {
    const line = permalinkLine(location.hash);
    if (line !== null) logViewerRef.current?.scrollToLine(line);
    // A viewer that this navigation mounted has the stage as its openingJump.
    const stageId = stageFragment(location.hash);
    if (stageId !== null) pipelineRef.current?.openStage(stageId);
    // Back leaves the stage of the address. A change of the tab also drops the fragment, and it keeps an open panel.
    else if (navigationType === "POP") pipelineRef.current?.leaveStage();
    else pipelineRef.current?.dropAwaitedStage();
    if (stageId !== null && viewerWasMountedRef.current) {
      logViewerRef.current?.scrollToStage(stageId, addressDoneRef.current !== logRunId);
    }
  }, [location.key, location.hash, logRunId, navigationType]);
  useEffect(() => {
    viewerWasMountedRef.current = logViewerRef.current !== null;
  });
  const lineAddress = (line: number) => {
    const next = new URLSearchParams(searchParams);
    next.set("tab", "log");
    return { search: `?${next}`, hash: `#L${line}` };
  };
  const [legendOpen, setLegendOpen] = useState(false);
  const shortcutsButtonRef = useRef<HTMLButtonElement>(null);
  const closeLegend = useCallback(() => {
    setLegendOpen(false);
    shortcutsButtonRef.current?.focus();
  }, []);

  const artifactsQuery = useQuery({
    queryKey: ["run-artifacts", run?.runId],
    queryFn: () => listRunArtifacts(run!.runId),
    enabled: !!run,
  });
  const testsQuery = useQuery({
    queryKey: ["run-tests", run?.runId],
    queryFn: () => listRunTests(run!.runId),
    enabled: !!run,
  });
  const changesQuery = useQuery({
    queryKey: ["run-changes", run?.runId],
    queryFn: () => listRunChanges(run!.runId),
    enabled: !!run,
  });
  // The script read gates the Replay control. It runs only for a finished
  // run and only for a caller who holds the write grant. A failed read shows
  // no control and no reason.
  const scriptQuery = useQuery({
    queryKey: ["run-script", run?.runId],
    queryFn: () => getRunScript(run!.runId),
    enabled: !!run && isTerminal(run) && canWrite,
  });
  const [replayOpen, setReplayOpen] = useState(false);
  // The restart read gates the Restart from stage control, like the script
  // read gates Replay. It runs only for a finished run and a caller with the
  // write grant. A failed read shows no control.
  const restartQuery = useQuery({
    queryKey: ["run-restart", run?.runId],
    queryFn: () => getRunRestart(run!.runId),
    enabled: !!run && isTerminal(run) && canWrite,
  });
  const [restartOpen, setRestartOpen] = useState(false);
  const neighborsQuery = useQuery({
    queryKey: ["run-neighbors", tenant, job],
    queryFn: () => listRuns(tenant!, job!, { limit: 100 }),
    enabled: !!tenant && !!job,
  });

  const cancelMutation = useMutation({
    mutationFn: () => cancelRun(run!.runId),
    onSuccess: () => {
      toast("Cancel requested");
      refetch();
    },
    onError: () => toast("Cancel failed"),
  });

  // The write routes answer 202 with a request, not an outcome, so each toast
  // says "requested". Only the refetched record clears an entry.
  const proceedInputMutation = useMutation({
    mutationFn: (v: { inputId: string; parameters: Record<string, string> }) =>
      proceedRunInput(run!.runId, v.inputId, v.parameters),
    onSuccess: () => {
      toast("Proceed requested");
      refetch();
    },
    onError: () => toast("Proceed failed"),
  });

  const abortInputMutation = useMutation({
    mutationFn: (inputId: string) => abortRunInput(run!.runId, inputId),
    onSuccess: () => {
      toast("Abort requested");
      refetch();
    },
    onError: () => toast("Abort failed"),
  });

  const rerunMutation = useMutation({
    mutationFn: () => rerunRun(run!.runId),
    onSuccess: (res) => {
      toast("Re-run requested");
      if (tenant && job) {
        navigate(
          `/pipelines/${encodeURIComponent(tenant)}/${encodeURIComponent(job)}/${encodeURIComponent(res.runId)}`,
          { state: { requested: true } },
        );
      }
    },
    onError: () => toast("Re-run failed"),
  });

  const [confirming, setConfirming] = useState<"cancel" | "rerun" | null>(null);
  const act = (control: "cancel" | "rerun") => (control === "cancel" ? cancelMutation : rerunMutation).mutate();
  // A control asks first when it changes a task run of the build.
  const ask = (control: "cancel" | "rerun") => {
    if (control === "cancel" ? agentTasks.some(isLiveTask) : agentTasks.length > 0) setConfirming(control);
    else act(control);
  };

  // A refusal can mean that another person answered, so each outcome reads the approval and the record again.
  const decide = async ({ entry, approval }: TaskApproval, reason: string | null) => {
    const { text, failed } = await decideTaskApproval(approval, reason);
    const tenant = entry.taskTenant ?? "";
    const name = taskName(entry);
    void queryClient.invalidateQueries({ predicate: (q) => isTaskRunKey(q.queryKey, tenant, name) });
    void queryClient.invalidateQueries({ queryKey: ["agent-task", tenant, name] });
    await Promise.all([readApprovals(), refetch()]);
    // The text of a refusal shows in its row. An outcome with no row left shows as a toast.
    if (!failed || !showsApproval(queryClient, approval)) toast(text);
    return failed ? text : null;
  };

  const downloadArtifact = useCallback(
    async (path: string) => {
      if (!run) return;
      try {
        const blob = await downloadRunArtifact(run.runId, path);
        const url = URL.createObjectURL(blob);
        const a = document.createElement("a");
        a.href = url;
        a.download = path.split("/").pop() || path;
        document.body.appendChild(a);
        a.click();
        a.remove();
        URL.revokeObjectURL(url);
      } catch {
        toast("Download failed");
      }
    },
    [run, toast],
  );

  // The neighbours are the builds next to this one in the newest-first list.
  // Outside that list, both are undefined and the controls stay disabled.
  const neighbors = useMemo(() => {
    const items = neighborsQuery.data?.items ?? [];
    const idx = run ? items.findIndex((r) => r.runId === run.runId) : -1;
    return idx === -1
      ? { older: undefined, newer: undefined }
      : { older: items[idx + 1], newer: items[idx - 1] };
  }, [neighborsQuery.data, run]);

  const openAdjacentBuild = useCallback(
    (direction: "older" | "newer") => {
      if (!run || !tenant || !job) return;
      const target = neighbors[direction];
      if (!target) return;
      const tabSuffix = isTabId(tabParam) ? `?tab=${tabParam}` : "";
      navigate(
        `/pipelines/${encodeURIComponent(tenant)}/${encodeURIComponent(job)}/${encodeURIComponent(target.runId)}${tabSuffix}`,
      );
    },
    [run, tenant, job, neighbors, tabParam, navigate],
  );

  useEffect(() => {
    function handleKey(e: KeyboardEvent) {
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      const target = e.target;
      if (target instanceof HTMLElement) {
        if (target.tagName === "INPUT" || target.tagName === "TEXTAREA" || target.isContentEditable) return;
      }
      if (isPaletteOpen()) return;
      if (e.key === "?") {
        if (legendOpen) closeLegend();
        else setLegendOpen(true);
        return;
      }
      // While the list is open, no other key acts. Escape closes it.
      if (legendOpen) {
        if (e.key === "Escape") closeLegend();
        return;
      }
      switch (e.key) {
        case "j":
          openAdjacentBuild("older");
          break;
        case "k":
          openAdjacentBuild("newer");
          break;
        case "l":
          logViewerRef.current?.focusViewer();
          break;
        case "/":
          e.preventDefault();
          logViewerRef.current?.focusSearch();
          break;
        case "f":
          logViewerRef.current?.toggleFollow();
          break;
        case "t":
          logViewerRef.current?.toggleTimestamps();
          break;
        default:
          return;
      }
    }
    document.addEventListener("keydown", handleKey);
    return () => document.removeEventListener("keydown", handleKey);
  }, [openAdjacentBuild, legendOpen, closeLegend]);

  const testTotals = testsQuery.data?.totals;
  // The suite rows arrive sorted by the reader. The tab shows them in
  // response order and sorts no row.
  const suiteRows = testsQuery.data?.items ?? [];
  // The response carries the failed cases first and the skipped cases
  // after. The tab keeps that order and sorts no row.
  const caseRows = testsQuery.data?.cases ?? [];
  const caseGroups = useMemo(() => groupTestCases(caseRows), [caseRows]);
  const testReport = testsQuery.data?.report;

  const docTitle =
    !run || !tenant
      ? null
      : isNotStarted(run)
        ? notStartedTitle(tenant, run.tenantFolder, run.jobPath)
        : buildTitle(tenant, run, describeRunState(run).label);
  useDocumentTitle(docTitle);

  if (status === "loading") {
    return (
      <div className={styles.page}>
        <div className={styles.loading}>Loading build...</div>
      </div>
    );
  }
  if (status === "forbidden") return <ForbiddenPage />;
  if (status === "recordStoreUnreachable") return <RecordStoreUnreachablePage onRetry={refetch} />;
  if (status === "recordStoreOff") {
    return (
      <RecoveryState
        kind="error"
        title="Pipeline history is off"
        message="This Varroa install has no build record store."
        onRetry={refetch}
      />
    );
  }
  if (status === "error") return <GenericErrorPage onRetry={refetch} />;
  if (status === "notFoundPolling" || status === "notFoundSettled" || status === "gone") {
    return (
      <div className={styles.page}>
        <div className={styles.notFound}>
          <h1>Run not found</h1>
          <p>{status === "gone" ? "This run no longer exists." : "This run may still be starting."}</p>
        </div>
      </div>
    );
  }
  if (status === "requested") {
    return (
      <div className={styles.page}>
        <div className={styles.pending}>
          <h1>Requested</h1>
          <p>Waiting for the build to start...</p>
        </div>
      </div>
    );
  }
  if (status === "notStarted") {
    return (
      <div className={styles.page}>
        <div className={styles.pending}>
          <h1>Not started</h1>
          <p>The reason is not available.</p>
        </div>
      </div>
    );
  }
  if (!run) return <GenericErrorPage onRetry={refetch} />;

  // A refused trigger started no build, so the page shows a terminal card
  // instead of the stages, the duration, and the build number. The card
  // renders here, not inside the requested or the not-started block: a
  // record now exists, so neither block runs.
  if (isNotStarted(run)) {
    return (
      <div className={styles.page}>
        {tenant && (
          <JobBreadcrumbs tenant={tenant} tenantFolder={run.tenantFolder} jobPath={run.jobPath} current="Not started" />
        )}
        <div className={`${styles.triggerFailed} ${styles[`tone_${runTone("notStarted")}`]}`} role="alert">
          <h1>Build not started</h1>
          <p>{TRIGGER_REASON_SENTENCES[run.triggerReasonCode ?? ""] ?? TRIGGER_REASON_FALLBACK}</p>
          {run.triggerError && <p className={styles.mono}>{run.triggerError}</p>}
          <p>Re-run starts with each parameter&apos;s declared default.</p>
        </div>
        {canWrite && (
          <div className={styles.actions}>
            <Button
              variant="ghost"
              size="sm"
              onClick={() => rerunMutation.mutate()}
              disabled={!!run.retryRunId || rerunMutation.isPending}
            >
              <RotateCcw size={14} aria-hidden="true" /> Re-run
            </Button>
          </div>
        )}
      </div>
    );
  }

  const desc = describeRunState(run);
  // A started task run can outlive its build. It never changes the result of the build.
  const lateTasks = lateTaskCount(run);
  const interrupted = runGlyph({ status: run.status, result: run.result }) === "interrupted";
  // The page names the reason only when nothing else explains the button: an
  // unfinished run and a run with a retry have their own signs.
  const rerunRefusal = isTerminal(run) && !run.retryRunId ? rerunRefusalText(run.rerunRefusal) : undefined;
  const rerunDisabled = !!run.retryRunId || !!run.rerunRefusal || !isTerminal(run);
  const cancelable = !isTerminal(run);
  const replayable = canWrite && isTerminal(run) && scriptQuery.data?.replayable === true;
  const restartable = canWrite && isTerminal(run) && restartQuery.data?.restartable === true;

  const jobLeaf = relativeJob(run.tenantFolder, run.jobPath).split("/").pop();
  // A run that a cancel ended in the queue has no build, so the header names
  // the cancel in place of a build number.
  const cancelledBeforeStart = isCancelledBeforeStart(run);

  const tabs = [
    { id: "log", label: "Log" },
    { id: "artifacts", label: `Artifacts${artifactsQuery.data ? ` (${artifactsQuery.data.items.length})` : ""}` },
    { id: "tests", label: `Tests${testTotals ? ` (${testTotals.total})` : ""}` },
    { id: "changes", label: `Changes${changesQuery.data ? ` (${changesQuery.data.items.length})` : ""}` },
  ];

  return (
    <div className={styles.page}>
      <div className={styles.head}>
        {tenant && (
          <JobBreadcrumbs
            tenant={tenant}
            tenantFolder={run.tenantFolder}
            jobPath={run.jobPath}
            current={cancelledBeforeStart ? "Cancelled" : `#${run.buildNumber ?? "?"}`}
          />
        )}
        <div className={styles.headTop}>
          <h1 className={styles.title}>
            {jobLeaf} · {cancelledBeforeStart ? "Build cancelled before it started" : `Build #${run.buildNumber ?? "?"}`}
          </h1>
          <span className={`${styles.statusPill} ${styles[`tone_${desc.tone}`]}`}>{desc.label}</span>
          {lateTasks > 0 && (
            <span className={styles.lateTasks}>{plural(lateTasks, "task run still runs", "task runs still run")}</span>
          )}
          <nav aria-label="Build navigation" className={styles.buildNav}>
            <Button
              variant="ghost"
              size="sm"
              aria-keyshortcuts="j"
              onClick={() => openAdjacentBuild("older")}
              disabled={!neighbors.older}
            >
              <ChevronLeft size={14} aria-hidden="true" /> Older
            </Button>
            <Button
              variant="ghost"
              size="sm"
              aria-keyshortcuts="k"
              onClick={() => openAdjacentBuild("newer")}
              disabled={!neighbors.newer}
            >
              Newer <ChevronRight size={14} aria-hidden="true" />
            </Button>
            <span className={styles.shortcutsAnchor}>
              <Button
                ref={shortcutsButtonRef}
                variant="ghost"
                size="sm"
                aria-keyshortcuts="?"
                aria-expanded={legendOpen}
                onClick={() => (legendOpen ? closeLegend() : setLegendOpen(true))}
              >
                <Keyboard size={14} aria-hidden="true" /> Shortcuts
              </Button>
              <ShortcutLegend
                open={legendOpen}
                onClose={closeLegend}
                extra={assistantSwitchOn ? [{ key: "a", action: "Open the assistant" }] : []}
              />
            </span>
          </nav>
        </div>
        <RunMetadata run={run} tenant={tenant} job={job} />
        {/* The summary row renders the run's own summary line. It hides
            itself when the record carries no summary. */}
        {run.summary && (
          <div className={styles.ranWith}>
            <span className={styles.ranWithLabel}>Summary</span>
            <span>{run.summary}</span>
          </div>
        )}
        {run.dismissal && (
          <DismissedLine runId={run.runId} dismissal={run.dismissal} canWrite={canWrite} onRestored={refetch} />
        )}
        {canWrite && (
          <div className={styles.actions}>
            {cancelable && (
              <Button variant="ghost" size="sm" onClick={() => ask("cancel")} disabled={cancelMutation.isPending}>
                <XCircle size={14} aria-hidden="true" /> Cancel
              </Button>
            )}
            <Button
              variant="ghost"
              size="sm"
              onClick={() => ask("rerun")}
              disabled={rerunDisabled || rerunMutation.isPending}
              aria-describedby={rerunRefusal ? "rerun-refusal" : undefined}
            >
              <RotateCcw size={14} aria-hidden="true" /> Re-run
            </Button>
            {replayable && (
              <Button variant="ghost" size="sm" onClick={() => setReplayOpen(true)}>
                <Repeat size={14} aria-hidden="true" /> Replay
              </Button>
            )}
            {restartable && (
              <Button variant="ghost" size="sm" onClick={() => setRestartOpen(true)}>
                <StepForward size={14} aria-hidden="true" /> Restart from stage
              </Button>
            )}
          </div>
        )}
        {/* The interrupted banner carries the sentence for its own run. */}
        {canWrite && !interrupted && rerunRefusal && (
          <p id="rerun-refusal" className={styles.actionNote}>
            {rerunRefusal}
          </p>
        )}
      </div>

      <ApprovalBar
        approvals={approvals}
        buildWaits={run.status === "RUNNING" && waitsForPerson(agentTasks)}
        onShow={(entry) => pipelineRef.current?.showTask(entry)}
        onDecide={decide}
      />

      {run.status === "DUPLICATE" && <div className={styles.duplicateNotice}>{DUPLICATE_RUN_NOTE}</div>}

      {/* A missing start time is the never-started signal. A real run can
          hold a null build number after a number conflict, but every real
          run holds a start time. */}
      {interrupted && (
        <div className={`${styles.interruptedBanner} ${styles[`tone_${desc.tone}`]}`} role="alert">
          <span>{interruptedText(run)}</span>
          {!run.startedAt && <span> The build never started on the cell.</span>}
          {run.retryRunId && tenant && job && (
            <a
              href={`/pipelines/${encodeURIComponent(tenant)}/${encodeURIComponent(job)}/${encodeURIComponent(run.retryRunId)}`}
            >
              View retry
            </a>
          )}
          {!run.startedAt && <p>Re-run starts with each parameter&apos;s declared default.</p>}
          {rerunRefusal && <p id="rerun-refusal">{rerunRefusal}</p>}
        </div>
      )}

      {/* The notice names the newest cancel or input answer Jenkins
          refused. A later successful command does not remove it, so the
          notice states its own time. */}
      {run.commandRefusal && (
        <div className={styles.refusalNotice} role="status">
          {describeCommandRefusal(run.commandRefusal)}
        </div>
      )}

      {run.rejectedSignature && (
        <div className={styles.rejectedBanner} role="alert">
          <span>
            The script sandbox refused <code>{run.rejectedSignature}</code>. An operator approves a
            signature on the cell pool.
          </span>
        </div>
      )}

      {run.waiting && (
        <div className={styles.waitNotice} role="status">
          {run.waiting.kind === "cell"
            ? `Waiting on the tenant cap of cell ${run.waiting.cell ?? ""}: ${waitCountText(run.waiting)}.`
            : `Waiting on concurrency limit ${run.waiting.limit ?? ""}: ${waitCountText(run.waiting)}.`}
        </div>
      )}

      <RunLinksCard runId={run.runId} upstream={run.upstream} downstream={run.downstream} />

      <NotesCard mode="run" runId={run.runId} canWrite={canWrite} hasDigest={!!run.digest} />

      <TargetApprovalsCard kind="run" targetRef={run.runId} run={{ tenant: run.tenant, tenantFolder: run.tenantFolder, jobPath: run.jobPath }} viewer={viewerSubject} />

      {/* The digest card sits above the Quality card and under the
          interrupted banner. Each part renders on its own, so a digest that
          carries one part shows that part alone. */}
      {run.digest && (
        <Card title="Digest">
          {run.digest.stage && <p className={styles.digestStage}><strong>{run.digest.stage}</strong>{run.digest.error ? `: ${run.digest.error}` : ""}</p>}
          {run.digest.failedTests && (
            <p>{run.digest.failedTests.failed} failed{typeof run.digest.failedTests.skipped === "number" ? `, ${run.digest.failedTests.skipped} skipped` : ""}{typeof run.digest.failedTests.total === "number" ? ` of ${run.digest.failedTests.total}` : ""}</p>
          )}
          {/* The list names the digest's own failed cases. It holds at most
              ten entries, and it is absent when the digest names no case. */}
          {!!run.digest.failedTests?.cases?.length && tenant && job && (
            <ul className={styles.digestCases} aria-label="Failed test cases">
              {run.digest.failedTests.cases.map((c) => (
                <li key={`${c.suite}/${c.caseKey}`}>
                  <Link
                    to={testCaseHref(tenant, job, c.caseKey)}
                    state={{ className: c.className, name: c.name } satisfies TestCaseLinkState}
                    className={styles.mono}
                  >
                    {c.className} › {c.name}
                  </Link>
                </li>
              ))}
            </ul>
          )}
          {/* The link keeps the location state, because the page reads the
              record again when the requested flag changes. */}
          {showsFirstError(firstErrorLine, run.result) && (
            <p>
              <Link to={lineAddress(firstErrorLine)} state={location.state} className={styles.digestLogLink}>
                First error in the log · line {firstErrorLine}
              </Link>
            </p>
          )}
          {run.digest.logTail && <pre className={`${styles.mono} ${styles.digestTail}`}>{run.digest.logTail}</pre>}
        </Card>
      )}

      {/* A pending input sits under the digest card and above the Quality
          card. The write gate is the page's own, so a caller who cannot
          write sees the answer controls gone. */}
      {!!run.inputs?.length && (
        <PendingInputCard
          inputs={run.inputs}
          canWrite={canWrite}
          busyInputId={
            proceedInputMutation.isPending
              ? proceedInputMutation.variables?.inputId
              : abortInputMutation.isPending
                ? abortInputMutation.variables
                : null
          }
          onProceed={(inputId, parameters) => proceedInputMutation.mutateAsync({ inputId, parameters })}
          onAbort={(inputId) => abortInputMutation.mutateAsync(inputId)}
        />
      )}

      {tenant && job && <QualityCard quality={run.quality} tenant={tenant} jobPath={job} />}

      <StageFrame
        key={run.runId}
        stages={run.stages ?? EMPTY_STAGES}
        frames={logFramesRef.current}
        version={logVersion}
        terminal={isTerminal(run)}
        current={stageInView?.runId === run.runId ? stageInView.stageId : null}
        reveal={addressStage}
        agentTasks={agentTasks}
      >
      <PipelineCard
        ref={pipelineRef}
        onSelect={selectStage}
        skipTo={tabDomId("run", activeTab)}
        approvals={approvals}
      />

      <Tabs
        tabs={tabs}
        activeTab={activeTab}
        onSelect={(id) => setActiveTab(id as TabId)}
        idBase="run"
        ariaLabel="Run output"
      />

      <div {...tabPanelProps("run", activeTab)}>
      {activeTab === "log" && (
        <StageBar onSelect={selectStage}>
          <RunLogViewer
            ref={logViewerRef}
            runId={run.runId}
            frames={logFramesRef.current}
            version={logVersion}
            runTerminal={isTerminal(run)}
            logFinalized={run.logFinalized === true}
            stages={run.stages ?? EMPTY_STAGES}
            runResult={run.result}
            onStageInView={reportStage}
            openingJump={openingJump}
            onAddressDone={addressDone}
          />
        </StageBar>
      )}

      {activeTab === "artifacts" && (
        <div className={styles.tableScroll}>
          <table className={styles.table}>
            <thead>
              <tr>
                <th>Path</th>
                <th>Size</th>
                <th></th>
              </tr>
            </thead>
            <tbody>
              {(artifactsQuery.data?.items ?? []).map((a) => (
                <tr key={a.path}>
                  <td>{breakablePath(a.path)}</td>
                  <td>{plural(a.sizeBytes, "byte", "bytes")}</td>
                  <td>
                    <button
                      type="button"
                      disabled={!a.downloadable}
                      title={a.downloadable ? undefined : "Stored locally by Jenkins; not downloadable"}
                      onClick={() => downloadArtifact(a.path)}
                    >
                      Download
                    </button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {activeTab === "tests" && (
        <div className={styles.testsTab}>
          {testsQuery.isError ? (
            <p className={styles.testsNotice}>The run's test results could not be loaded.</p>
          ) : (
            <p className={styles.testsSummary}>{testsSummary(testTotals)}</p>
          )}
          <p className={styles.testsNotice}>
            Failed and skipped cases only, at most 500. The test report holds every case.
          </p>
          {testReport && (
            <div className={styles.reportLine}>
              <span className={styles.ranWithLabel}>Test report</span>
              <span className={styles.mono}>{testReport.path}</span>
              <span>{plural(testReport.sizeBytes, "byte", "bytes")}</span>
              <button
                type="button"
                disabled={!testReport.downloadable}
                title={testReport.downloadable ? undefined : "Stored locally by Jenkins; not downloadable"}
                onClick={() => downloadArtifact(testReport.path)}
              >
                Download
              </button>
            </div>
          )}
          {caseRows.length > 0 && tenant && job && (
            <div className={styles.tableScroll}>
              <table className={styles.table} aria-label="Test cases">
                <thead>
                  <tr>
                    {caseGroups.showClassColumn && <th>Class</th>}
                    <th>Test</th>
                    <th>Status</th>
                    <th>Duration</th>
                    <th>Error details</th>
                  </tr>
                </thead>
                {caseGroups.groups.map((group, index) => (
                  <tbody key={`${group.suite}/${index}`}>
                    <tr className={styles.groupRow}>
                      <th scope="rowgroup" colSpan={caseGroups.showClassColumn ? 5 : 4}>
                        {breakablePath(group.label)}
                        {group.secondary !== undefined && (
                          <span className={styles.groupSecondary}>{breakablePath(group.secondary)}</span>
                        )}
                      </th>
                    </tr>
                    {group.rows.map((c) => (
                      <tr key={`${c.suite}/${c.caseKey}`}>
                        {caseGroups.showClassColumn && (
                          <td className={styles.mono}>{breakablePath(c.className)}</td>
                        )}
                        <td>
                          <Link
                            to={testCaseHref(tenant, job, c.caseKey)}
                            state={{ className: c.className, name: c.name } satisfies TestCaseLinkState}
                          >
                            {breakablePath(c.name)}
                          </Link>
                        </td>
                        <td>{c.status}</td>
                        <td>{typeof c.durationMs === "number" ? formatDuration(c.durationMs) : null}</td>
                        <td>
                          {c.errorDetails ? <pre className={`${styles.mono} ${styles.caseError}`}>{c.errorDetails}</pre> : null}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                ))}
              </table>
            </div>
          )}
          {suiteRows.length > 0 && (
            <>
              <p className={styles.testsNotice}>At most 500 suites.</p>
              <div className={styles.tableScroll}>
                <table className={styles.table} aria-label="Test suites">
                  <thead>
                    <tr>
                      <th>Suite</th>
                      <th>Total</th>
                      <th>Failed</th>
                      <th>Skipped</th>
                    </tr>
                  </thead>
                  <tbody>
                    {suiteRows.map((s) => (
                      <tr key={s.suite}>
                        <td>{breakablePath(s.suite)}</td>
                        <td>{s.total}</td>
                        <td>{s.failed}</td>
                        <td>{s.skipped}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </>
          )}
        </div>
      )}

      {activeTab === "changes" && (
        <ul className={styles.changesList}>
          {(changesQuery.data?.items ?? []).map((c, i) => (
            <li key={i}>{JSON.stringify(c)}</li>
          ))}
        </ul>
      )}
      </div>
      </StageFrame>

      {confirming && (confirming === "rerun" || cancelable) && (
        <TaskControlConfirm
          control={confirming}
          entries={agentTasks}
          onClose={() => setConfirming(null)}
          onConfirm={() => {
            setConfirming(null);
            act(confirming);
          }}
        />
      )}

      {/* The replay response reports no outcome. The page opens the new
          run in the requested state, the path the re-run control takes. */}
      {restartOpen && restartable && restartQuery.data && (
        <RestartDrawer
          runId={run.runId}
          stages={restartQuery.data.stages}
          startsTasks={agentTasks.length > 0}
          onClose={() => setRestartOpen(false)}
          onSubmitted={(newRunId) => {
            setRestartOpen(false);
            if (tenant && job) {
              navigate(
                `/pipelines/${encodeURIComponent(tenant)}/${encodeURIComponent(job)}/${encodeURIComponent(newRunId)}`,
                { state: { requested: true } },
              );
            }
          }}
        />
      )}
      {replayOpen && replayable && scriptQuery.data && (
        <ReplayDrawer
          runId={run.runId}
          script={scriptQuery.data.script}
          loadedScripts={scriptQuery.data.loadedScripts ?? {}}
          startsTasks={agentTasks.length > 0}
          onClose={() => setReplayOpen(false)}
          onSubmitted={(newRunId) => {
            setReplayOpen(false);
            if (tenant && job) {
              navigate(
                `/pipelines/${encodeURIComponent(tenant)}/${encodeURIComponent(job)}/${encodeURIComponent(newRunId)}`,
                { state: { requested: true } },
              );
            }
          }}
        />
      )}
    </div>
  );
}
