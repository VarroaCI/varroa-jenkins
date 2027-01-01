import { memo, useLayoutEffect, useMemo, useRef } from "react";
import { Bot, ChevronDown, Hand } from "lucide-react";
import { plural } from "../../lib/plural";
import type { RunAgentTask } from "../../types";
import {
  HANG_HEIGHT,
  HEADING_HEIGHT,
  layoutHanging,
  NODE_HEIGHT,
  NODE_WIDTH,
  RING,
  type GraphMark,
  type PipelineLayout,
  type PlacedHeading,
} from "./pipelineLayout";
import { entryKey, stateList, taskMarks, taskState, taskStateText, type HiddenTasks, type TaskGroups } from "./runTasks";
import { HiddenTasksMark } from "./StageFrame";
import { describeStageStatus } from "./stageStatus";
import { cutName, cutReason, describeStage, timeText } from "./stageText";
import styles from "./PipelineGraph.module.css";

/** The space that stays free beside a node that the graph scrolls to. */
const SCROLL_MARGIN = 24;
const TEXT_X = 40;
const CLIP_ID = "pipeline-node-text";
/** The mark of a task and the mark of a wait have this width in the name row. */
const MARK_WIDTH = 16;
/**
 * The baselines of the text rows of a task node, by the count of its state lines.
 * The first row is the stage. The rows stay in the box, so no node moves.
 */
const TASK_ROWS: Record<number, readonly number[]> = { 1: [41, 56], 2: [36, 47.5, 59], 3: [30, 40, 50, 60] };

/** Each prop is a primitive value, so a change of one stage renders one node. */
interface GraphNodeProps {
  id: string;
  x: number;
  y: number;
  name: string;
  code: string;
  time: string;
  reason: string;
  /** The accessible name and the title. It holds each fact with no cut text. */
  text: string;
  marked: boolean;
  hasTask: boolean;
  /** The states of the first task runs, as TaskMarks.states. Empty for a stage with no state line. */
  taskStates: string;
  moreTasks: number;
  /** The count of the task runs that a closed bundle hides. */
  hiddenTasks: number;
  hiddenWait: boolean;
  /** True while the detail panel of the node is open. */
  expanded: boolean;
}

const GraphNode = memo(function GraphNode(props: GraphNodeProps) {
  const { id, x, y, name, code, time, reason, text, marked, hasTask, taskStates, moreTasks, hiddenTasks, hiddenWait, expanded } = props;
  const { icon: Icon, label, tone, running, notRun } = describeStageStatus(code);
  const states = stateList(taskStates);
  const rows = TASK_ROWS[states.length];
  // Three state lines need the space below a smaller name row.
  const dense = states.length === 3;
  const iconY = dense ? 13 : 20;
  const stateText = [label, time].filter(Boolean).join(" · ");
  // The count of the hidden task runs takes the end of the name row, and the task mark is before it.
  const countText = hiddenTasks > 0 ? String(hiddenTasks) : "";
  const countWidth = countText ? MARK_WIDTH + 7 * countText.length + (hiddenWait ? MARK_WIDTH : 0) + 4 : 0;
  const markWidth = hasTask ? MARK_WIDTH + 2 : 0;
  const end = NODE_WIDTH - 10;
  return (
    <g transform={`translate(${x} ${y})`}>
      <a
        href={`#stage-${id}`}
        data-key={id}
        className={`${styles.node} ${notRun ? styles.notRun : ""}`}
        aria-label={text}
        aria-current={marked ? "true" : undefined}
        aria-expanded={hasTask ? expanded : undefined}
      >
        <title>{text}</title>
        {running && (
          <rect
            className={styles.ring}
            x={1 - RING}
            y={1 - RING}
            width={NODE_WIDTH + 2 * RING - 2}
            height={NODE_HEIGHT + 2 * RING - 2}
            rx={15}
          />
        )}
        <rect className={styles.box} x={1} y={1} width={NODE_WIDTH - 2} height={NODE_HEIGHT - 2} rx={11} />
        <g transform={`translate(22 ${iconY})`} className={styles[`tone_${tone}`]}>
          <circle className={styles.disc} r={dense ? 8.5 : 10} />
          <g className={running ? styles.spin : undefined}>
            <Icon x={-6} y={-6} size={12} strokeWidth={2.75} aria-hidden="true" />
          </g>
        </g>
        <foreignObject x={TEXT_X} y={iconY - 10} width={end - TEXT_X - markWidth - countWidth} height={20}>
          <div className={styles.name}>{cutName(name)}</div>
        </foreignObject>
        {hasTask && (
          <Bot className={styles.taskMark} x={end - countWidth - 14} y={iconY - 7} size={14} aria-hidden="true" data-mark="task" />
        )}
        {countText && (
          <g className={hiddenWait ? styles.waits : styles.hidden} data-mark="hidden-tasks">
            <Bot x={end - countWidth + 4} y={iconY - 7} size={14} aria-hidden="true" />
            <text className={styles.count} x={end - countWidth + 4 + MARK_WIDTH} y={iconY + 4}>{countText}</text>
            {hiddenWait && <Hand x={end - 14} y={iconY - 7} size={14} aria-hidden="true" data-mark="approval" />}
          </g>
        )}
        <g clipPath={`url(#${CLIP_ID})`}>
          {states.length === 0 ? (
            <>
              <text className={styles.state} x={12} y={43}>{stateText}</text>
              {reason && <text className={styles.reason} x={12} y={57}>{cutReason(reason)}</text>}
            </>
          ) : (
            <>
              <text className={`${styles.state} ${styles[`rows_${states.length}`]}`} x={12} y={rows[0]}>
                {stateText}
                {reason && <tspan className={styles.reasonPart}> · {cutReason(reason)}</tspan>}
              </text>
              {states.map((state, i) => {
                const task = taskState(state);
                return (
                  <text
                    key={i}
                    data-task-line=""
                    className={`${styles.taskLine} ${styles[`rows_${states.length}`]} ${styles[`line_${task.tone}`]}`}
                    x={12}
                    y={rows[i + 1]}
                  >
                    {task.label}
                  </text>
                );
              })}
              {moreTasks > 0 && (
                <text className={`${styles.state} ${styles.rows_3}`} x={end} y={rows[3]} textAnchor="end">+{moreTasks} more</text>
              )}
            </>
          )}
        </g>
      </a>
    </g>
  );
});

const GraphEdge = memo(function GraphEdge({ path, done }: { path: string; done: boolean }) {
  return <path d={path} className={`${styles.edge} ${done ? styles.edgeDone : styles.edgeOpen}`} />;
});

/** A started task run of an ended build. The name of its node holds the same facts as text. */
const GraphHang = memo(function GraphHang({ id, x, y, path, task, state, stage, title }: {
  id: string;
  x: number;
  y: number;
  path: string;
  task: string;
  state: string;
  /** The name of the stage, when another element is between the node and the box. */
  stage: string;
  title: string;
}) {
  const { label, tone } = taskState(state);
  return (
    <g className={`${styles.hang} ${styles[`tone_${tone}`]}`} data-hang={id} aria-hidden="true">
      <title>{title}</title>
      <path className={styles.hangLine} d={path} />
      <rect className={styles.hangBox} x={x + 1} y={y + 1} width={NODE_WIDTH - 2} height={HANG_HEIGHT - 2} rx={9} />
      <Bot className={styles.taskMark} fill="none" x={x + 11} y={y + 6} size={14} />
      <foreignObject x={x + 31} y={y + 3} width={NODE_WIDTH - 41} height={HANG_HEIGHT - 6}>
        <div className={styles.hangTask}>{task}</div>
        <div className={styles.hangState}>{stage ? `${label} · ${stage}` : label}</div>
      </foreignObject>
    </g>
  );
});

function GraphHeading({ heading: h, shown, marked, hidden, onToggle }: {
  heading: PlacedHeading;
  shown: string | undefined;
  marked: boolean;
  /** The task runs that a closed list hides. The trunk node shows those of a closed bundle. */
  hidden: HiddenTasks | undefined;
  onToggle: (key: string) => void;
}) {
  const count = h.bundle ? plural(h.count, "branch", "branches") : plural(h.count, "stage", "stages");
  const text = h.bundle ? count : `${h.parent.name} · ${count}`;
  return (
    <foreignObject x={h.x} y={h.y} width={NODE_WIDTH} height={HEADING_HEIGHT}>
      <h3 className={styles.heading}>
        <button
          type="button"
          data-key={h.key}
          className={styles.toggle}
          aria-expanded={h.open}
          aria-current={marked ? "true" : undefined}
          aria-label={[`${h.bundle ? "Branches" : "Stages"} in ${h.parent.name}`, count, shown, hidden?.text].filter(Boolean).join(", ")}
          title={[text, shown].filter(Boolean).join(": ")}
          onClick={() => onToggle(h.key)}
        >
          <ChevronDown size={13} aria-hidden="true" className={h.open ? styles.up : undefined} />
          <span className={styles.toggleText}>{shown ? `${text}: ${shown}` : text}</span>
          {hidden && <HiddenTasksMark hidden={hidden} />}
        </button>
      </h3>
    </foreignObject>
  );
}

/**
 * PipelineGraph draws the stages of a run as one SVG at its native size. A wide
 * graph scrolls in its own box, and a move of the mark scrolls only that box.
 */
export function PipelineGraph({ layout, tasks, hanging, hidden, panelOf, marked, onSelect, onToggle }: {
  layout: PipelineLayout;
  tasks: TaskGroups;
  /** The task runs that hang below their node, by the id of the node. */
  hanging: ReadonlyMap<string, readonly RunAgentTask[]>;
  /** The task runs that each closed control hides, by the key of the control. */
  hidden: ReadonlyMap<string, HiddenTasks>;
  /** The id of the node whose detail panel is open. */
  panelOf: string | undefined;
  marked: GraphMark | undefined;
  onSelect: (stageId: string) => void;
  onToggle: (key: string) => void;
}) {
  const scrollRef = useRef<HTMLDivElement>(null);
  const markKey = marked?.key;

  // The dependency is the mark alone. A user who scrolls the graph or opens a
  // bundle keeps the position until the mark moves.
  useLayoutEffect(() => {
    const box = scrollRef.current;
    const at =
      layout.nodes.find((n) => n.stage.id === markKey) ?? layout.headings.find((h) => h.key === markKey);
    if (!box || !at) return;
    const left = at.x - SCROLL_MARGIN;
    const right = at.x + NODE_WIDTH + SCROLL_MARGIN;
    if (left < box.scrollLeft) box.scrollLeft = Math.max(0, left);
    else if (right > box.scrollLeft + box.clientWidth) box.scrollLeft = right - box.clientWidth;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [markKey]);

  const { hangs, height } = useMemo(
    () => layoutHanging(layout, new Map([...hanging].map(([id, entries]) => [id, entries.length]))),
    [layout, hanging],
  );

  const headingsOf = new Map<string, PlacedHeading[]>();
  for (const h of layout.headings) {
    headingsOf.set(h.parent.id, [...(headingsOf.get(h.parent.id) ?? []), h]);
  }

  return (
    <div className={styles.scroll} ref={scrollRef}>
      <svg
        className={styles.graph}
        width={layout.width}
        height={height}
        viewBox={`0 0 ${layout.width} ${height}`}
        onClick={(e) => {
          // One handler for all nodes, so a node has no function prop.
          const at = (e.target as Element).closest<SVGElement>("a[data-key], [data-hang]")?.dataset;
          const id = at?.key ?? at?.hang;
          if (id === undefined) return;
          e.preventDefault();
          onSelect(id);
        }}
      >
        <defs>
          <clipPath id={CLIP_ID}>
            <rect width={NODE_WIDTH - 10} height={NODE_HEIGHT} />
          </clipPath>
        </defs>
        {layout.edges.map((e) => (
          <GraphEdge key={e.key} path={e.path} done={e.done} />
        ))}
        {layout.nodes.flatMap(({ stage, x, y }) => {
          const isMarked = stage.id === markKey;
          const shown = isMarked ? marked?.shown : undefined;
          // A node states its own error, also when a nested stage repeats it.
          const marks = taskMarks(tasks.byStage.get(stage.id), hanging.get(stage.id));
          const headings = headingsOf.get(stage.id) ?? [];
          const bundle = headings.find((h) => h.bundle);
          const inside = bundle && hidden.get(bundle.key);
          const text = [
            describeStage({ ...stage, reason: stage.error }),
            shown && `Stage in view: ${shown}`,
            marks.text,
            inside?.text,
          ].filter(Boolean).join(". ");
          return [
            <GraphNode
              key={stage.id}
              id={stage.id}
              x={x}
              y={y}
              name={stage.name}
              code={stage.code}
              time={timeText(stage)}
              reason={stage.error ?? ""}
              text={text}
              marked={isMarked}
              hasTask={marks.hasTask}
              taskStates={marks.states}
              moreTasks={marks.more}
              hiddenTasks={inside?.count ?? 0}
              hiddenWait={inside?.waits ?? false}
              expanded={stage.id === panelOf}
            />,
            ...headings.map((h) => (
              <GraphHeading
                key={h.key}
                heading={h}
                // A closed bundle names the stage below its marked trunk node.
                shown={h.key === markKey || (h.bundle && shown) ? marked?.shown : undefined}
                marked={h.key === markKey}
                hidden={h.bundle ? undefined : hidden.get(h.key)}
                onToggle={onToggle}
              />
            )),
          ];
        })}
        {hangs.map(({ stage, index, x, y, path, apart }) => {
          const entry = hanging.get(stage.id)![index];
          return (
            <GraphHang
              key={`${stage.id}/${entryKey(entry)}`}
              id={stage.id}
              x={x}
              y={y}
              path={path}
              task={entry.task}
              state={entry.state}
              stage={apart ? stage.name : ""}
              title={`${entry.task}: ${taskStateText(entry)}`}
            />
          );
        })}
      </svg>
    </div>
  );
}
