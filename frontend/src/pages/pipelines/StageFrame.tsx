import { memo, useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import { ChevronDown, ChevronLeft, ChevronRight } from "lucide-react";
import { plural } from "../../lib/plural";
import type { RunStage } from "../../types";
import { formatDuration } from "./JobTree";
import type { StageStatus, StageTone } from "./stageStatus";
import {
  fallbackStage,
  railItems,
  timeSpan,
  useStageTree,
  type StageFrameEvent,
  type StageNode,
  type StageTree,
} from "./stageTree";
import styles from "./StageFrame.module.css";

export interface StageFrameProps {
  /** The stage list of the run record. */
  stages: RunStage[];
  /** Every log frame the page has received, oldest first. The rail reads only "stage" frames. */
  frames: readonly StageFrameEvent[];
  /** Counts the frames the page has appended. */
  version: number;
  /** True once the run has stopped. Live "stage" frames stop applying then. */
  terminal: boolean;
  /** The stage the log shows, as the log viewer reports it. Null when the log names none. */
  current: string | null;
  onSelect: (stageId: string) => void;
  /** The log viewer. */
  children: ReactNode;
}

const INDENT = 16;

/** The duration text of a stage. A stage that did not run has none. */
function timeText(n: StageNode): string {
  return n.status.notRun ? "" : formatDuration(n.durationMs);
}

/** The accessible name of a stage: its name, its status word, its duration, and its reason. */
function describeStage(n: StageNode): string {
  const parts = [n.status.label, timeText(n)].filter(Boolean).join(", ");
  return `${n.name}: ${parts}${n.reason ? `. ${n.reason}` : ""}`;
}

function holds(node: StageNode, target: StageNode | undefined): boolean {
  return node === target || node.children.some((c) => holds(c, target));
}

function StageMark({ status }: { status: StageStatus }) {
  const Icon = status.icon;
  return (
    <span className={`${styles.mark} ${styles[`tone_${status.tone}`]}`} aria-hidden="true">
      <Icon size={12} strokeWidth={2.75} className={status.running ? styles.spin : undefined} />
    </span>
  );
}

/** One bar on the time axis of the run. Every bar has the same axis, at each depth. */
function Track({ axis, span, tone, depth = 0 }: {
  axis: { start: number; duration: number };
  span: { start: number; duration: number } | undefined;
  tone: StageTone;
  depth?: number;
}) {
  if (!span) return null;
  const total = Math.max(1, axis.duration);
  return (
    <span className={styles.track} style={{ marginLeft: -depth * INDENT }} aria-hidden="true">
      <span
        className={`${styles.fill} ${styles[`fill_${tone}`]}`}
        style={{
          // The last 1.5% of the axis holds the 3px minimum of a very short bar.
          left: `${Math.min(98.5, ((span.start - axis.start) / total) * 100)}%`,
          width: `${(span.duration / total) * 100}%`,
        }}
      />
    </span>
  );
}

const StageRail = memo(function StageRail({ tree, current, onSelect }: {
  tree: StageTree;
  current: StageNode | undefined;
  onSelect: (stageId: string) => void;
}) {
  const [opened, setOpened] = useState<ReadonlySet<string>>(() => new Set());
  const listRef = useRef<HTMLOListElement>(null);
  const axis = timeSpan(tree.flat.map((f) => f.node));
  const currentId = current?.id;

  // The marked row stays in the view of a long list. Only the list scrolls,
  // never the page.
  useEffect(() => {
    const list = listRef.current;
    const row = list?.querySelector("[aria-current]");
    if (!list || !row) return;
    const box = list.getBoundingClientRect();
    const r = row.getBoundingClientRect();
    if (r.top < box.top) list.scrollTop -= box.top - r.top;
    else if (r.bottom > box.bottom) list.scrollTop += r.bottom - box.bottom;
  }, [currentId]);

  const toggleGroup = (key: string) =>
    setOpened((prev) => {
      const next = new Set(prev);
      if (!next.delete(key)) next.add(key);
      return next;
    });

  return (
    <>
      <div className={styles.head}>
        <span>{plural(tree.nodes.length, "stage", "stages")}</span>
        {axis && <span className={styles.time}>{formatDuration(axis.duration)}</span>}
      </div>
      <ol className={styles.list} ref={listRef}>
        {railItems(tree.nodes, opened).map((item) => {
          if (item.kind === "fold") {
            const { status } = item.stages[0];
            const span = timeSpan(item.stages);
            const time = status.notRun ? "" : formatDuration(span?.duration);
            const text = `${plural(item.stages.length, "stage", "stages")} ${status.label.toLowerCase()}`;
            // A closed group that holds the marked stage takes the mark and names the stage.
            const shown = !item.open && item.stages.some((s) => holds(s, current)) ? current : undefined;
            return (
              <li key={`fold-${item.key}`}>
                <button
                  type="button"
                  className={`${styles.row} ${styles.foldRow}`}
                  aria-expanded={item.open}
                  aria-current={shown ? "true" : undefined}
                  aria-label={[text, time, shown?.name].filter(Boolean).join(", ")}
                  title={item.stages.map((s) => s.name).join(", ")}
                  onClick={() => toggleGroup(item.key)}
                >
                  <StageMark status={status} />
                  <span className={styles.name}>
                    {text}{" "}
                    <ChevronDown size={13} aria-hidden="true" className={item.open ? styles.up : undefined} />
                  </span>
                  <span className={styles.time}>{time}</span>
                  {shown && <span className={styles.shown}>{shown.name}</span>}
                  {axis && <Track axis={axis} span={span} tone={status.tone} />}
                </button>
              </li>
            );
          }
          const { node, depth } = item.flat;
          return (
            <li key={node.id}>
              <a
                href={`#stage-${node.id}`}
                className={styles.row}
                style={{ paddingLeft: 12 + depth * INDENT }}
                aria-current={node.id === currentId ? "true" : undefined}
                aria-label={describeStage(node)}
                title={node.reason ? `${node.name}: ${node.reason}` : node.name}
                onClick={(e) => {
                  e.preventDefault();
                  onSelect(node.id);
                }}
              >
                <StageMark status={node.status} />
                <span className={styles.name}>{node.name}</span>
                <span className={styles.time}>{timeText(node)}</span>
                {node.status.tone !== "ok" && !node.status.running && (
                  <span className={`${styles.note} ${styles[`tone_${node.status.tone}`]}`}>
                    {node.status.label}
                    {node.reason && `: ${node.reason}`}
                  </span>
                )}
                {axis && <Track axis={axis} span={timeSpan([node])} tone={node.status.tone} depth={depth} />}
              </a>
            </li>
          );
        })}
      </ol>
    </>
  );
});

/**
 * StageFrame puts the stage rail and the log viewer in one frame. A narrow
 * frame shows a stage bar in place of the rail, and the bar opens the list.
 * A run with one stage shows only the bar, at every width.
 */
export function StageFrame({ stages, frames, version, terminal, current, onSelect, children }: StageFrameProps) {
  const tree = useStageTree(stages, frames, version, terminal);
  const [open, setOpen] = useState(false);
  const barRef = useRef<HTMLButtonElement>(null);
  const { flat } = tree;
  const single = flat.length <= 1;
  const node = (current === null ? undefined : tree.owner.get(current)) ?? fallbackStage(flat);
  const at = flat.findIndex((f) => f.node === node);

  // The list closes on a selection, so the focus goes back to the control
  // that opened it.
  const pick = useCallback(
    (stageId: string) => {
      if (open) {
        barRef.current?.focus({ preventScroll: true });
        setOpen(false);
      }
      onSelect(stageId);
    },
    [open, onSelect],
  );

  return (
    <div className={styles.box}>
      <div className={`${styles.frame} ${single ? styles.single : ""}`}>
        <nav
          className={styles.nav}
          aria-label="Stages"
          onKeyDown={(e) => {
            if (e.key !== "Escape" || !open) return;
            setOpen(false);
            barRef.current?.focus();
          }}
        >
          <div className={styles.bar}>
            {!single && (
              <button
                type="button"
                className={styles.step}
                aria-label="Previous stage"
                disabled={at <= 0}
                onClick={() => pick(flat[at - 1].node.id)}
              >
                <ChevronLeft size={18} aria-hidden="true" />
              </button>
            )}
            {node ? (
              <button
                ref={barRef}
                type="button"
                className={styles.barMain}
                aria-expanded={single ? undefined : open}
                aria-label={
                  single
                    ? describeStage(node)
                    : `${describeStage(node)}. ${plural(tree.nodes.length, "stage", "stages")}`
                }
                onClick={() => (single ? pick(node.id) : setOpen(!open))}
              >
                <StageMark status={node.status} />
                <span className={styles.barText}>
                  <span className={styles.barName}>{node.name}</span>
                  <span className={styles.barLabel}>{node.status.label}</span>
                </span>
                <span className={styles.barTime}>
                  <span>{timeText(node)}</span>
                  {!single && (
                    <span className={styles.barCount}>
                      {plural(tree.nodes.length, "stage", "stages")}
                      <ChevronDown size={13} aria-hidden="true" className={open ? styles.up : undefined} />
                    </span>
                  )}
                </span>
              </button>
            ) : (
              <p className={styles.empty}>This run has no stages.</p>
            )}
            {!single && (
              <button
                type="button"
                className={styles.step}
                aria-label="Next stage"
                disabled={at === -1 || at >= flat.length - 1}
                onClick={() => pick(flat[at + 1].node.id)}
              >
                <ChevronRight size={18} aria-hidden="true" />
              </button>
            )}
          </div>
          {node?.reason && (
            <div className={`${styles.barReason} ${styles[`tone_${node.status.tone}`]}`}>Reason: {node.reason}</div>
          )}
          {!single && (
            <div className={`${styles.rail} ${open ? styles.open : ""}`}>
              <StageRail tree={tree} current={node} onSelect={pick} />
            </div>
          )}
        </nav>
        <div className={styles.log}>{children}</div>
      </div>
    </div>
  );
}
