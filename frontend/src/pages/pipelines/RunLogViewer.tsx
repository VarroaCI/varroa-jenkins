import {
  useCallback,
  useEffect,
  useImperativeHandle,
  useMemo,
  useRef,
  useState,
} from "react";
import type { Ref } from "react";
import { elementScroll, useVirtualizer } from "@tanstack/react-virtual";
import { ChevronDown, ChevronRight, Search as SearchIcon } from "lucide-react";
import { runLogUrl } from "../../api/client";
import type {
  RunStage,
  RunLogEndEvent,
  RunLogGapEvent,
  RunLogLineEvent,
  RunLogLiveEvent,
  RunLogMetaEvent,
  RunLogStageEvent,
} from "../../types";
import { parseAnsiLine } from "./ansi";
import type { BodyRow, GroupState, LogRow, StageInfo } from "./logRows";
import {
  buildLogRows,
  followedStage,
  hiddenGroupOfLine,
  stageAt,
  stageJumpIds,
  stageJumpIndex,
} from "./logRows";
import { describeStageStatus } from "./stageStatus";
import styles from "./RunLogViewer.module.css";

/** The subset of useEventStream's frame shape RunLogViewer reads. */
export interface RunLogViewerEvent {
  type: string;
  data: unknown;
}

export interface RunLogViewerProps {
  runId: string;
  /**
   * Every log frame the page has received, oldest first. The viewer reads the
   * frames the page hands it, so a frame survives a switch to another tab and
   * back.
   */
  frames: readonly RunLogViewerEvent[];
  /**
   * Counts the frames the page has appended. The viewer applies the frames it
   * has not applied yet when this value changes, so no frame of a burst is
   * lost.
   */
  version: number;
  /** True once the run has stopped, whether or not the log has finalized. */
  runTerminal: boolean;
  /**
   * True when the run record reports the log finalized. The stream sends its
   * end event only on its first poll tick, so the viewer reads this flag to
   * keep a finished log from reading as still being written.
   */
  logFinalized: boolean;
  /**
   * The run record's stage list. The viewer reads it only to resolve a stage
   * with no lines of its own to its descendants.
   */
  stages?: readonly RunStage[];
  /**
   * The run's result, such as FAILURE or SUCCESS. Empty while the run has
   * no result. The viewer shows the first-error control only for a failing
   * result.
   */
  runResult?: string;
  /**
   * Reports the id of the stage the log shows, on each change. It is null
   * when the log names no stage. The viewer is the only source of this
   * value, so a click, a scroll, a jump, and Follow never disagree.
   */
  onStageInView?: (stageId: string | null) => void;
  /**
   * The stage jump of the mount. The viewer reads it one time. Null starts no
   * stage jump. Without it, a #stage-<id> fragment gives a jump that also
   * scrolls the page.
   */
  openingJump?: StageJump | null;
  /** Tells the page that the stage jump of the address ended, so no later mount scrolls the page. */
  onAddressDone?: () => void;
}

/** A jump to a stage. page is true for the address of the page alone, which also scrolls the page. */
export interface StageJump {
  stageId: string;
  page: boolean;
}

/** The target of the last jump. Its stage stays marked until the reader scrolls. */
type JumpTarget = { stageId: string } | { line: number };

/** The results for which the viewer shows the first-error control. */
const FIRST_ERROR_RESULTS = new Set(["FAILURE", "UNSTABLE", "ABORTED", "INTERRUPTED"]);

/**
 * Reports whether a jump to the first error line shows. The viewer's control
 * and the Digest card's link both read this rule, so they show together.
 */
export function showsFirstError(line: number | undefined, runResult: string | undefined): line is number {
  return !!line && !!runResult && FIRST_ERROR_RESULTS.has(runResult);
}

/** Commands the build page issues into the viewer: keyboard shortcuts and stage selection. */
export interface RunLogViewerHandle {
  focusSearch(): void;
  focusViewer(): void;
  toggleFollow(): void;
  toggleTimestamps(): void;
  /** Moves the log to a stage. page also scrolls the page, for the address of a stage alone. */
  scrollToStage(stageId: string, page?: boolean): void;
  scrollToLine(line: number): void;
}

const NO_STAGES: readonly RunStage[] = [];

/** The noun that follows a line count: "1 line", "2 lines". */
function lineWord(count: number): string {
  return count === 1 ? "line" : "lines";
}

/** Answers the line a `#L<n>` fragment names, and null for any other fragment. */
export function permalinkLine(hash: string): number | null {
  const m = /^#L(\d+)$/.exec(hash);
  return m ? Number(m[1]) : null;
}

/** Answers the stage a `#stage-<id>` fragment names, else null. */
export function stageFragment(hash: string): string | null {
  const m = /^#stage-(.+)$/.exec(hash);
  if (!m) return null;
  try {
    return decodeURIComponent(m[1]);
  } catch {
    // A malformed percent escape names no stage. The page still renders.
    return null;
  }
}

export function RunLogViewer({
  runId,
  frames,
  version,
  runTerminal,
  logFinalized,
  stages = NO_STAGES,
  runResult,
  onStageInView,
  openingJump,
  onAddressDone,
  ref,
}: RunLogViewerProps & { ref?: Ref<RunLogViewerHandle> }) {
  const [body, setBody] = useState<BodyRow[]>([]);
  const [stageInfo, setStageInfo] = useState<Map<string, StageInfo>>(() => new Map());
  // The collapse state is per viewer and is not persisted. Every stage
  // starts expanded, and every agent manifest starts folded.
  const [collapsedStages, setCollapsedStages] = useState<Set<string>>(() => new Set());
  const [expandedFolds, setExpandedFolds] = useState<Set<number>>(() => new Set());
  const groupState = useMemo<GroupState>(
    () => ({ collapsedStages, expandedFolds }),
    [collapsedStages, expandedFolds],
  );
  const rows = useMemo<LogRow[]>(
    () => buildLogRows(body, stageInfo, groupState),
    [body, stageInfo, groupState],
  );
  const wrapRef = useRef<HTMLDivElement>(null);
  const [meta, setMeta] = useState<RunLogMetaEvent | null>(null);
  const [live, setLive] = useState(false);
  const [ended, setEnded] = useState<RunLogEndEvent | null>(null);
  const [follow, setFollow] = useState(true);
  // The log is done once the run is terminal and the log is finalized, or
  // once the end frame arrives. A done log has nothing to follow.
  const logDone = runTerminal && (logFinalized || ended !== null);
  // The meta frame counts only the lines stored when the stream opened. Once
  // the end frame arrives, its value replaces the meta value, and an absent
  // value means the finalized log has no failure line.
  const firstErrorLine = ended ? ended.firstErrorLine : meta?.firstErrorLine;
  const followOn = follow && !logDone;
  const [showTimestamps, setShowTimestamps] = useState(false);
  const [search, setSearch] = useState("");
  const [highlightedLine, setHighlightedLine] = useState<number | null>(null);
  // A stage jump waits until a header of that stage, or of one of its
  // descendants, exists.
  const [pendingStage, setPendingStage] = useState<StageJump | null>(() => {
    if (openingJump !== undefined) return openingJump;
    const stageId = stageFragment(window.location.hash);
    return stageId === null ? null : { stageId, page: true };
  });
  // A selection of the user wins over a line that the address still names.
  const [pendingLine, setPendingLine] = useState<number | null>(() =>
    pendingStage === null ? permalinkLine(window.location.hash) : null,
  );
  // A jump target can sit below the first row of the view: a line jump
  // centers its line, and the last stage of a log cannot reach the top. The
  // target therefore names the stage until the reader scrolls.
  const [target, setTarget] = useState<JumpTarget | null>(() => {
    if (pendingLine !== null) return { line: pendingLine };
    return pendingStage !== null ? { stageId: pendingStage.stageId } : null;
  });

  const scrollRef = useRef<HTMLDivElement>(null);
  const searchRef = useRef<HTMLInputElement>(null);
  const lastScrollTopRef = useRef(0);
  // The position of the virtualizer's last own scroll. The scroll handler
  // reads it to tell a scroll of the reader from a scroll of the viewer.
  const writtenTopRef = useRef<number | null>(null);

  // The count of frames this viewer has applied. The count starts at zero,
  // so a remount replays every frame the page holds.
  const appliedRef = useRef(0);
  // The sequences that already have a gap row. The server sends every gap
  // again on each reconnect, so the viewer shows one row per sequence.
  const gapSeqsRef = useRef<Set<number>>(new Set());

  const virtualizer = useVirtualizer({
    count: rows.length,
    getScrollElement: () => scrollRef.current,
    estimateSize: () => 22,
    overscan: 20,
    scrollToFn: (offset, options, instance) => {
      elementScroll(offset, options, instance);
      writtenTopRef.current = scrollRef.current?.scrollTop ?? null;
    },
  });

  // A jump to a line and the stage of the address also scroll the page, when
  // the viewer box is not fully in the window. The box's scroll margin keeps
  // its top under the sticky top bar.
  const bringViewerIntoView = useCallback(() => {
    const r = scrollRef.current?.getBoundingClientRect();
    if (!r || r.top < 0 || r.bottom > window.innerHeight) {
      wrapRef.current?.scrollIntoView?.({ block: "start" });
    }
  }, []);

  // The frames that carry no log row: the manifest, a stage boundary, the
  // live flag, and the closing frame.
  const applyFrame = useCallback((frame: RunLogViewerEvent) => {
    if (frame.type === "meta") {
      setMeta(frame.data as RunLogMetaEvent);
    } else if (frame.type === "live") {
      setLive((frame.data as RunLogLiveEvent).active);
    } else if (frame.type === "end") {
      setEnded(frame.data as RunLogEndEvent);
    }
  }, []);

  // One render carries a whole burst of frames, so the viewer applies every
  // frame it has not applied yet, in order, when the version changes. The
  // count moves to the end of the list, so the next run applies only the
  // frames after it, and a shorter list leaves no stale count behind.
  useEffect(() => {
    const pending = frames.slice(appliedRef.current);
    appliedRef.current = frames.length;

    // A run of line and gap frames becomes one body commit. A remount
    // replays a whole log in one render, and one commit per frame would copy
    // the row list once per frame. A stage frame does not place a header by
    // its position in the stream. It updates the stage names, and the rows
    // place each header before the first line that carries its stage.
    let appended: BodyRow[] = [];
    const stageFrames: RunLogStageEvent[] = [];
    const flush = () => {
      if (appended.length === 0) return;
      const batch = appended;
      appended = [];
      setBody((prev) => [...prev, ...batch]);
    };

    for (const frame of pending) {
      if (frame.type === "line") {
        const ev = frame.data as RunLogLineEvent;
        appended.push({ kind: "line", ...ev });
      } else if (frame.type === "gap") {
        const ev = frame.data as RunLogGapEvent;
        if (gapSeqsRef.current.has(ev.seq)) continue;
        gapSeqsRef.current.add(ev.seq);
        appended.push({ kind: "gap", seq: ev.seq, off: ev.off });
      } else if (frame.type === "stage") {
        stageFrames.push(frame.data as RunLogStageEvent);
      } else {
        applyFrame(frame);
      }
    }
    flush();
    if (stageFrames.length > 0) {
      setStageInfo((prev) => {
        const next = new Map(prev);
        for (const ev of stageFrames) {
          next.set(ev.stageId, {
            name: ev.name || prev.get(ev.stageId)?.name || ev.stageId,
            status: ev.status,
          });
        }
        return next;
      });
    }
  }, [version, frames, applyFrame]);

  // Follow keeps the viewport at the newest line as rows arrive.
  useEffect(() => {
    if (followOn && rows.length > 0) {
      virtualizer.scrollToIndex(rows.length - 1, { align: "end" });
    }
    // virtualizer is a fresh object identity most renders; rows.length and
    // followOn are the only real triggers for this effect.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [rows.length, followOn]);

  // A pending permalink or search jump resolves once its target row exists.
  useEffect(() => {
    if (pendingLine == null) return;
    const idx = rows.findIndex((r) => r.kind === "line" && r.n === pendingLine);
    if (idx === -1) {
      // A line that a collapsed stage or a folded manifest hides opens
      // those groups first. The rows change, and this effect runs again.
      const hidden = hiddenGroupOfLine(body, groupState, pendingLine);
      if (hidden?.stageId !== undefined) {
        const sid = hidden.stageId;
        setCollapsedStages((prev) => {
          const next = new Set(prev);
          next.delete(sid);
          return next;
        });
      }
      if (hidden?.foldKey !== undefined) {
        const key = hidden.foldKey;
        setExpandedFolds((prev) => new Set(prev).add(key));
      }
      return;
    }
    // This effect turns follow off for every resolved jump: a permalink,
    // a search hit, or the first error. The scroll events of one frame
    // coalesce, so the scroll handler never sees the jump as a scroll up,
    // and the next row batch would otherwise pull the viewport to the end.
    setFollow(false);
    virtualizer.scrollToIndex(idx, { align: "center" });
    bringViewerIntoView();
    setHighlightedLine(pendingLine);
    setPendingLine(null);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [rows, pendingLine, body, groupState]);

  // A pending stage jump resolves once a header of that stage, or of one of
  // its descendants, exists. A resolved jump turns Follow off, so the next
  // batch of rows does not pull the view to the end.
  useEffect(() => {
    if (pendingStage == null) return;
    const ids = stageJumpIds(pendingStage.stageId, stages);
    const idx = stageJumpIndex(rows, ids);
    if (idx === -1) return;
    setCollapsedStages((prev) => {
      const next = new Set(prev);
      for (const id of ids) next.delete(id);
      return next;
    });
    setFollow(false);
    virtualizer.scrollToIndex(idx, { align: "start" });
    if (pendingStage.page) bringViewerIntoView();
    setPendingStage(null);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [rows, pendingStage, stages]);

  // The jump of the address ends when it resolves, when another action drops
  // it, or when the viewer unmounts.
  const addressPending = pendingStage?.page === true;
  useEffect(() => {
    if (!addressPending) return;
    // A person who scrolls the page during the wait keeps the position. The
    // jump inside the log stays.
    const keepPage = () => setPendingStage((jump) => jump && { ...jump, page: false });
    window.addEventListener("scroll", keepPage);
    return () => {
      window.removeEventListener("scroll", keepPage);
      onAddressDone?.();
    };
  }, [addressPending, onAddressDone]);

  const dropJump = useCallback(() => {
    setTarget(null);
    setPendingLine(null);
    setPendingStage(null);
  }, []);

  // Only a scroll of the reader ends a jump or turns Follow off. The browser
  // also fires a scroll event for each scroll of the virtualizer. It fires
  // one more when the rows measure smaller than their estimate: the content
  // shrinks, and the browser moves the view up to the new end.
  const handleScroll = useCallback((e: React.UIEvent<HTMLDivElement>) => {
    const { scrollTop: top, scrollHeight, clientHeight } = e.currentTarget;
    const up = top < lastScrollTopRef.current;
    lastScrollTopRef.current = top;
    const written = writtenTopRef.current !== null && Math.abs(top - writtenTopRef.current) <= 1;
    const clamped = up && Math.abs(scrollHeight - clientHeight - top) <= 1;
    if (written || clamped) return;
    writtenTopRef.current = null;
    if (up) setFollow(false);
    dropJump();
  }, [dropJump]);

  const toggleFollow = useCallback(() => {
    dropJump();
    setFollow((f) => !f);
  }, [dropJump]);

  const jumpToLine = useCallback((n: number) => {
    setPendingStage(null);
    setPendingLine(n);
    setTarget({ line: n });
  }, []);

  // The search covers every body line, including the lines that a
  // collapsed group hides. A hit in a hidden group opens that group.
  const runSearch = useCallback(() => {
    if (!search) return;
    const needle = search.toLowerCase();
    const match = body.find((r) => r.kind === "line" && r.text.toLowerCase().includes(needle));
    if (match && match.kind === "line") jumpToLine(match.n);
  }, [search, body, jumpToLine]);

  const toggleStage = useCallback((stageId: string) => {
    setCollapsedStages((prev) => {
      const next = new Set(prev);
      if (next.has(stageId)) next.delete(stageId);
      else next.add(stageId);
      return next;
    });
  }, []);

  const toggleFold = useCallback((key: number) => {
    setExpandedFolds((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  }, []);

  useImperativeHandle(
    ref,
    () => ({
      focusSearch: () => searchRef.current?.focus(),
      focusViewer: () => scrollRef.current?.focus(),
      toggleFollow: () => {
        if (!logDone) toggleFollow();
      },
      toggleTimestamps: () => setShowTimestamps((t) => !t),
      scrollToStage: (stageId: string, page = false) => {
        setPendingLine(null);
        setPendingStage({ stageId, page });
        setTarget({ stageId });
      },
      scrollToLine: jumpToLine,
    }),
    [logDone, jumpToLine, toggleFollow],
  );
  // The stage selection's own expansion runs in the pending-stage effect,
  // which waits for the header of the stage to exist.

  // The overscan rows above the view do not count. The virtualizer instance
  // is stable across renders, and a scroll re-renders the viewer, so this is
  // computed on every render.
  const firstViewIndex =
    virtualizer.getVirtualItemForOffset(virtualizer.scrollOffset ?? 0)?.index ??
    virtualizer.getVirtualItems()[0]?.index ??
    0;
  // Undefined until the first report, so a new viewer always replaces the
  // value of the viewer before it.
  const reportedStageRef = useRef<string | null | undefined>(undefined);
  // Runs after every commit. The virtualizer is mutable, and React can discard
  // a render that already read a new first row. A dependency list would then
  // hold that row, and the next commit would skip the report.
  useEffect(() => {
    let stageId: string | null = null;
    if (target && "stageId" in target) {
      stageId = target.stageId;
    } else {
      const lineIndex = target ? rows.findIndex((r) => r.kind === "line" && r.n === target.line) : -1;
      if (lineIndex !== -1) stageId = stageAt(rows, lineIndex, stageInfo);
      else if (followOn) stageId = followedStage(rows, firstViewIndex, stageInfo, reportedStageRef.current ?? null);
      else stageId = stageAt(rows, firstViewIndex, stageInfo);
    }
    if (stageId === reportedStageRef.current) return;
    reportedStageRef.current = stageId;
    onStageInView?.(stageId);
  });

  return (
    <div className={styles.wrap} ref={wrapRef}>
      <div className={styles.toolbar}>
        <div className={styles.searchBox}>
          <SearchIcon size={14} aria-hidden="true" />
          <input
            ref={searchRef}
            type="text"
            placeholder="Search"
            aria-label="Search the log"
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") runSearch();
            }}
          />
        </div>
        {showsFirstError(firstErrorLine, runResult) && (
          <button type="button" className={styles.errorJump} onClick={() => jumpToLine(firstErrorLine)}>
            First error · line {firstErrorLine}
          </button>
        )}
        <button
          type="button"
          aria-pressed={showTimestamps}
          className={styles.toggle}
          onClick={() => setShowTimestamps((t) => !t)}
        >
          Timestamps
        </button>
        <button
          type="button"
          aria-pressed={followOn}
          disabled={logDone}
          className={styles.toggle}
          onClick={toggleFollow}
        >
          Follow
        </button>
        <a
          className={styles.rawLink}
          href={runLogUrl(runId, { raw: true })}
          target="_blank"
          rel="noreferrer"
        >
          Raw
        </a>
        {live && <span className={styles.liveBadge}>Live</span>}
      </div>

      {runTerminal && !logFinalized && meta !== null && !ended && (
        <p className={styles.notice}>The log is still being written.</p>
      )}
      {ended && !ended.logComplete && (
        <div className={styles.incompleteBanner} role="alert">
          The log is incomplete: {ended.incompleteReason || "reason not reported"}.
        </div>
      )}

      <div
        ref={scrollRef}
        className={styles.scroll}
        tabIndex={0}
        aria-label="Console log"
        onScroll={handleScroll}
      >
        <div style={{ height: virtualizer.getTotalSize(), width: "100%", position: "relative" }}>
          {virtualizer.getVirtualItems().map((item) => {
            const row = rows[item.index];
            if (!row) return null;
            return (
              <div
                key={item.key}
                data-index={item.index}
                ref={virtualizer.measureElement}
                style={{
                  position: "absolute",
                  top: 0,
                  left: 0,
                  width: "100%",
                  transform: `translateY(${item.start}px)`,
                }}
              >
                {row.kind === "header" && (
                  <button
                    type="button"
                    className={styles.header}
                    id={row.continued ? undefined : `stage-${row.stageId}`}
                    aria-expanded={!row.collapsed}
                    onClick={() => toggleStage(row.stageId)}
                  >
                    {row.collapsed ? <ChevronRight size={14} aria-hidden="true" /> : <ChevronDown size={14} aria-hidden="true" />}
                    <span>
                      {row.name}: {describeStageStatus(row.status).label}
                      {row.continued && " (continued)"}
                    </span>
                    <span className={styles.headerCount}>· {row.lineCount} {lineWord(row.lineCount)}</span>
                  </button>
                )}
                {row.kind === "fold" && (
                  <button
                    type="button"
                    className={styles.fold}
                    aria-expanded={!row.collapsed}
                    onClick={() => toggleFold(row.key)}
                  >
                    {row.collapsed ? <ChevronRight size={14} aria-hidden="true" /> : <ChevronDown size={14} aria-hidden="true" />}
                    Agent pod manifest · {row.lineCount} {lineWord(row.lineCount)}
                  </button>
                )}
                {row.kind === "gap" && (
                  <div className={styles.gap}>Missing bytes at sequence {row.seq}.</div>
                )}
                {row.kind === "line" && (
                  <div
                    id={`L${row.n}`}
                    className={`${styles.line} ${row.n === highlightedLine ? styles.highlighted : ""}`}
                  >
                    {showTimestamps && (
                      <span className={styles.ts}>{new Date(row.ts).toLocaleTimeString()}</span>
                    )}
                    <span className={styles.lineNo}>{row.n}</span>
                    <span className={styles.text}>
                      {parseAnsiLine(row.text).map((span, i) => (
                        <span
                          key={i}
                          style={{
                            color: span.fg,
                            fontWeight: span.bold ? 700 : undefined,
                            opacity: span.dim ? 0.6 : undefined,
                            textDecoration: span.underline ? "underline" : undefined,
                          }}
                        >
                          {span.text}
                        </span>
                      ))}
                    </span>
                  </div>
                )}
              </div>
            );
          })}
        </div>
      </div>
    </div>
  );
}
