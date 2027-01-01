import { createContext, memo, useCallback, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { Bot, ChevronDown, ChevronLeft, ChevronRight, Hand } from "lucide-react";
import { plural } from "../../lib/plural";
import type { RunAgentTask, RunStage } from "../../types";
import { formatDuration } from "./JobTree";
import { NARROW_FRAME_PX } from "./pipelineLayout";
import {
  entryKey,
  groupTasks,
  hangingTasks,
  hiddenTasks,
  stateList,
  taskMarks,
  taskState,
  taskStateText,
  type HiddenTasks,
  type TaskGroups,
  type TaskMarks,
} from "./runTasks";
import type { StageStatus, StageTone } from "./stageStatus";
import { describeStage, timeText } from "./stageText";
import {
  fallbackStage,
  flattenStages,
  railItems,
  timeSpan,
  useStageTree,
  type StageFrameEvent,
  type StageNode,
  type StageTree,
} from "./stageTree";
import styles from "./StageFrame.module.css";

const INDENT = 16;
const NO_TASKS: readonly RunAgentTask[] = [];
const NO_HANGING: ReadonlyMap<string, readonly RunAgentTask[]> = new Map();

export interface StageFrameProps {
  /** The stage list of the run record. */
  stages: RunStage[];
  /** Every log frame the page has received, oldest first. The frame reads only "stage" frames. */
  frames: readonly StageFrameEvent[];
  /** Counts the frames the page has appended. */
  version: number;
  /** True once the run has stopped. Live "stage" frames stop applying then. */
  terminal: boolean;
  /** The stage the log shows, as the log viewer reports it. Null when the log names none. */
  current: string | null;
  /** The stage that the address names. The list opens the closed group that holds it. */
  reveal?: string | null;
  /** The task runs of the run record. */
  agentTasks?: readonly RunAgentTask[];
  children: ReactNode;
}

interface Stages {
  tree: StageTree;
  /** The one marked stage of the graph, of the list, and of the stage bar. */
  marked: StageNode | undefined;
  /** True for a frame below NARROW_FRAME_PX. */
  narrow: boolean;
  reveal: string | null;
  /** The task runs of each stage. */
  tasks: TaskGroups;
  /** The task runs that hang below their stage. Empty until the build ends. */
  hanging: ReadonlyMap<string, readonly RunAgentTask[]>;
}

const StagesContext = createContext<Stages | null>(null);

export function useStages(): Stages {
  const stages = useContext(StagesContext);
  if (!stages) throw new Error("useStages needs a StageFrame around it");
  return stages;
}

/**
 * StageFrame is the column that holds the Pipeline card, the tabs, and the log.
 * It gives them one stage tree and one marked stage, and its width selects the
 * form of the stages.
 */
export function StageFrame({ stages, frames, version, terminal, current, reveal = null, agentTasks = NO_TASKS, children }: StageFrameProps) {
  const tree = useStageTree(stages, frames, version, terminal);
  const marked = (current === null ? undefined : tree.owner.get(current)) ?? fallbackStage(tree.flat);
  const columnRef = useRef<HTMLDivElement>(null);
  const [narrow, setNarrow] = useState(false);

  // The first read runs before the paint, so a phone never shows the graph.
  useLayoutEffect(() => {
    const column = columnRef.current;
    if (!column || typeof ResizeObserver === "undefined") return;
    const read = (width: number) => {
      if (width > 0) setNarrow(width < NARROW_FRAME_PX);
    };
    read(column.getBoundingClientRect().width);
    const observer = new ResizeObserver((entries) => read(entries[entries.length - 1].contentRect.width));
    observer.observe(column);
    return () => observer.disconnect();
  }, []);

  const tasks = useMemo(() => groupTasks(agentTasks, tree.owner), [agentTasks, tree]);
  const hanging = useMemo(() => (terminal ? hangingTasks(tasks) : NO_HANGING), [terminal, tasks]);
  const value = useMemo(
    () => ({ tree, marked, narrow, reveal, tasks, hanging }),
    [tree, marked, narrow, reveal, tasks, hanging],
  );
  return (
    <StagesContext value={value}>
      <div ref={columnRef} className={styles.column}>{children}</div>
    </StagesContext>
  );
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

/** The task mark and the state lines of one stage. The name of the control holds them as text. */
function TaskStates({ hasTask, states, more }: Omit<TaskMarks, "text">) {
  const shown = stateList(states);
  if (!hasTask) return null;
  return (
    <span className={styles.tasks} aria-hidden="true">
      <Bot size={14} />
      {shown.length > 0 && (
        <span className={styles.taskStates}>
          {shown.map((state, i) => {
            const { label, tone } = taskState(state);
            return <span key={i} className={styles[`tone_${tone}`]}>{label}</span>;
          })}
          {more > 0 && <span>+{more} more</span>}
        </span>
      )}
    </span>
  );
}

/** The started task runs of one stage of an ended build. The name of the row holds them as text. */
function HangingTasks({ entries, depth = 0, onSelect }: {
  entries: readonly RunAgentTask[] | undefined;
  depth?: number;
  onSelect: () => void;
}) {
  if (!entries) return null;
  return (
    <div className={styles.hanging} style={{ marginLeft: 21 + depth * INDENT }} aria-hidden="true" onClick={onSelect}>
      {entries.map((e) => (
        <div key={entryKey(e)} className={`${styles.hang} ${styles[`tone_${taskState(e.state).tone}`]}`} data-hang="">
          <span className={styles.hangTask}>{e.task}</span>
          <span>{taskStateText(e)}</span>
        </div>
      ))}
    </div>
  );
}

/** The task runs that a closed control hides, as a count and an approval mark. */
export function HiddenTasksMark({ hidden }: { hidden: Pick<HiddenTasks, "count" | "waits"> }) {
  if (hidden.count === 0) return null;
  return (
    <span className={`${styles.hiddenTasks} ${hidden.waits ? styles.tone_warn : ""}`} aria-hidden="true">
      <Bot size={13} />
      {hidden.count}
      {hidden.waits && <Hand size={13} />}
    </span>
  );
}

/** The mark, the name, the status word, and the time of one stage. */
function StageSummary({ node, count }: { node: StageNode; count?: ReactNode }) {
  return (
    <>
      <StageMark status={node.status} />
      <span className={styles.barText}>
        <span className={styles.barName}>{node.name}</span>
        <span className={styles.barLabel}>{node.status.label}</span>
      </span>
      <span className={styles.barTime}>
        <span>{timeText(node)}</span>
        {count}
      </span>
    </>
  );
}

function Reason({ node }: { node: StageNode }) {
  if (!node.reason) return null;
  return <div className={`${styles.barReason} ${styles[`tone_${node.status.tone}`]}`}>Reason: {node.reason}</div>;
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

/**
 * StageList shows one row for each stage. A run with one stage shows one header
 * row and no list.
 */
export const StageList = memo(function StageList({ tree, tasks, hanging = NO_HANGING, current, reveal = null, panelOf, panel, onPanelHidden, onSelect }: {
  tree: StageTree;
  tasks: TaskGroups;
  hanging?: ReadonlyMap<string, readonly RunAgentTask[]>;
  current: StageNode | undefined;
  /** A stage whose closed group opens one time. */
  reveal?: string | null;
  /** The node whose detail panel is open. Its row shows the panel below it. */
  panelOf?: StageNode;
  panel?: ReactNode;
  /** Called when the user closes the group that holds the open panel. */
  onPanelHidden?: () => void;
  onSelect: (stageId: string) => void;
}) {
  const [opened, setOpened] = useState<ReadonlySet<string>>(() => new Set());
  const listRef = useRef<HTMLOListElement>(null);
  const axis = timeSpan(tree.flat.map((f) => f.node));
  const currentId = current?.id;

  const [revealed, setRevealed] = useState<string | null>(null);
  if (reveal !== null && reveal !== revealed && tree.owner.has(reveal)) {
    setRevealed(reveal);
    const target = tree.owner.get(reveal);
    const group = railItems(tree.nodes, opened).find(
      (i) => i.kind === "fold" && i.stages.some((s) => holds(s, target)),
    );
    if (group?.kind === "fold") setOpened(new Set(opened).add(group.key));
  }

  // A group never hides the open panel. A later record can put its stage in a closed group.
  const panelGroup = panelOf && railItems(tree.nodes, opened).find(
    (i) => i.kind === "fold" && i.stages.some((s) => holds(s, panelOf)),
  );
  if (panelGroup?.kind === "fold" && !panelGroup.open) setOpened(new Set(opened).add(panelGroup.key));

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

  // An opened panel shows from the row of its stage. Only the list scrolls.
  const panelId = panelOf?.id;
  useEffect(() => {
    const list = listRef.current;
    const item = list?.querySelector("[data-panel]")?.closest("li");
    if (!list || !item) return;
    const box = list.getBoundingClientRect();
    const r = item.getBoundingClientRect();
    if (r.bottom > box.bottom) list.scrollTop += Math.min(r.top - box.top, r.bottom - box.bottom);
  }, [panelId]);

  const toggleGroup = (key: string, open: boolean) => {
    if (open && panelGroup?.kind === "fold" && panelGroup.key === key) onPanelHidden?.();
    setOpened((prev) => {
      const next = new Set(prev);
      if (!next.delete(key)) next.add(key);
      return next;
    });
  };
  const nameOf = (node: StageNode, text: string) => [describeStage(node), text].filter(Boolean).join(". ");

  const single = tree.flat.length === 1 ? tree.flat[0].node : undefined;
  if (single) {
    const marks = taskMarks(tasks.byStage.get(single.id), hanging.get(single.id));
    return (
      <>
        <button
          type="button"
          className={styles.header}
          data-key={single.id}
          aria-current={single === current ? "true" : undefined}
          aria-expanded={marks.hasTask && onPanelHidden ? panelOf === single : undefined}
          aria-label={nameOf(single, marks.text)}
          onClick={() => onSelect(single.id)}
        >
          <StageSummary node={single} count={<TaskStates hasTask={marks.hasTask} states={marks.states} more={marks.more} />} />
        </button>
        <Reason node={single} />
        {panelOf === single && <div className={`${styles.list} ${styles.withPanel}`}>{panel}</div>}
        <HangingTasks entries={hanging.get(single.id)} onSelect={() => onSelect(single.id)} />
      </>
    );
  }

  return (
    <ol className={panelOf ? `${styles.list} ${styles.withPanel}` : styles.list} ref={listRef}>
      {railItems(tree.nodes, opened).map((item) => {
        if (item.kind === "fold") {
          const { status } = item.stages[0];
          const span = timeSpan(item.stages);
          const time = status.notRun ? "" : formatDuration(span?.duration);
          const text = `${plural(item.stages.length, "stage", "stages")} ${status.label.toLowerCase()}`;
          // A closed group that holds the marked stage takes the mark and names the stage.
          const shown = !item.open && item.stages.some((s) => holds(s, current)) ? current : undefined;
          const hidden = hiddenTasks(
            item.open || tasks.byStage.size === 0
              ? []
              : flattenStages(item.stages).flatMap(({ node }) => tasks.byStage.get(node.id) ?? []),
          );
          return (
            <li key={`fold-${item.key}`}>
              <button
                type="button"
                className={`${styles.row} ${styles.foldRow}`}
                aria-expanded={item.open}
                aria-current={shown ? "true" : undefined}
                aria-label={[text, time, shown?.name, hidden.text].filter(Boolean).join(", ")}
                title={item.stages.map((s) => s.name).join(", ")}
                onClick={() => toggleGroup(item.key, item.open)}
              >
                <StageMark status={status} />
                <span className={styles.name}>
                  {text}{" "}
                  <ChevronDown size={13} aria-hidden="true" className={item.open ? styles.up : undefined} />
                  <HiddenTasksMark hidden={hidden} />
                </span>
                <span className={styles.time}>{time}</span>
                {shown && <span className={styles.shown}>{shown.name}</span>}
                {axis && <Track axis={axis} span={span} tone={status.tone} />}
              </button>
            </li>
          );
        }
        const { node, depth } = item.flat;
        const marks = taskMarks(tasks.byStage.get(node.id), hanging.get(node.id));
        return (
          <li key={node.id}>
            <a
              href={`#stage-${node.id}`}
              className={styles.row}
              data-key={node.id}
              style={{ paddingLeft: 12 + depth * INDENT }}
              aria-current={node.id === currentId ? "true" : undefined}
              aria-expanded={marks.hasTask && onPanelHidden ? node === panelOf : undefined}
              aria-label={nameOf(node, marks.text)}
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
              <TaskStates hasTask={marks.hasTask} states={marks.states} more={marks.more} />
              {axis && <Track axis={axis} span={timeSpan([node])} tone={node.status.tone} depth={depth} />}
            </a>
            {node === panelOf && panel}
            <HangingTasks entries={hanging.get(node.id)} depth={depth} onSelect={() => onSelect(node.id)} />
          </li>
        );
      })}
    </ol>
  );
});

/**
 * StageBar is the frame around the log viewer. In a narrow frame, it shows the
 * marked stage in one bar above the log, and the bar opens the list. A run with
 * one stage needs no bar, because the card shows its one header row.
 */
export function StageBar({ onSelect, children }: {
  onSelect: (stageId: string) => void;
  /** The log viewer. It keeps its place when the bar comes or goes. */
  children: ReactNode;
}) {
  const { tree, marked, narrow, tasks } = useStages();
  const [open, setOpen] = useState(false);
  const barRef = useRef<HTMLButtonElement>(null);
  const { flat } = tree;
  const at = flat.findIndex((f) => f.node === marked);
  const node = narrow && flat.length > 1 ? marked : undefined;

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
    <div className={styles.box} data-stage-bar={node ? "" : undefined}>
      {node && (
        <div
          role="group"
          aria-label="Stage in view"
          className={styles.barGroup}
          onKeyDown={(e) => {
            if (e.key !== "Escape" || !open) return;
            setOpen(false);
            barRef.current?.focus();
          }}
        >
          <div className={styles.bar}>
            <button
              type="button"
              className={styles.step}
              aria-label="Previous stage"
              disabled={at <= 0}
              onClick={() => pick(flat[at - 1].node.id)}
            >
              <ChevronLeft size={18} aria-hidden="true" />
            </button>
            <button
              ref={barRef}
              type="button"
              className={styles.barMain}
              aria-expanded={open}
              aria-label={`${describeStage(node)}. ${plural(tree.nodes.length, "stage", "stages")}`}
              onClick={() => setOpen(!open)}
            >
              <StageSummary
                node={node}
                count={
                  <span className={styles.barCount}>
                    {plural(tree.nodes.length, "stage", "stages")}
                    <ChevronDown size={13} aria-hidden="true" className={open ? styles.up : undefined} />
                  </span>
                }
              />
            </button>
            <button
              type="button"
              className={styles.step}
              aria-label="Next stage"
              disabled={at === -1 || at >= flat.length - 1}
              onClick={() => pick(flat[at + 1].node.id)}
            >
              <ChevronRight size={18} aria-hidden="true" />
            </button>
          </div>
          <Reason node={node} />
          {open && (
            <div className={styles.barList}>
              <StageList tree={tree} tasks={tasks} current={node} onSelect={pick} />
            </div>
          )}
        </div>
      )}
      <div className={styles.log}>{children}</div>
    </div>
  );
}
