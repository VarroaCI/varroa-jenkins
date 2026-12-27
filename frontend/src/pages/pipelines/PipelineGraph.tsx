import { memo, useLayoutEffect, useRef } from "react";
import { ChevronDown } from "lucide-react";
import { plural } from "../../lib/plural";
import {
  HEADING_HEIGHT,
  NODE_HEIGHT,
  NODE_WIDTH,
  RING,
  type GraphMark,
  type PipelineLayout,
  type PlacedHeading,
} from "./pipelineLayout";
import { describeStageStatus } from "./stageStatus";
import { cutName, cutReason, describeStage, timeText } from "./stageText";
import styles from "./PipelineGraph.module.css";

/** The space that stays free beside a node that the graph scrolls to. */
const SCROLL_MARGIN = 24;
const TEXT_X = 40;
const CLIP_ID = "pipeline-node-text";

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
}

const GraphNode = memo(function GraphNode({ id, x, y, name, code, time, reason, text, marked }: GraphNodeProps) {
  const { icon: Icon, label, tone, running, notRun } = describeStageStatus(code);
  return (
    <g transform={`translate(${x} ${y})`}>
      <a
        href={`#stage-${id}`}
        data-key={id}
        className={`${styles.node} ${notRun ? styles.notRun : ""}`}
        aria-label={text}
        aria-current={marked ? "true" : undefined}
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
        <g transform="translate(22 20)" className={styles[`tone_${tone}`]}>
          <circle className={styles.disc} r={10} />
          <g className={running ? styles.spin : undefined}>
            <Icon x={-6} y={-6} size={12} strokeWidth={2.75} aria-hidden="true" />
          </g>
        </g>
        <foreignObject x={TEXT_X} y={10} width={NODE_WIDTH - TEXT_X - 10} height={20}>
          <div className={styles.name}>{cutName(name)}</div>
        </foreignObject>
        <g clipPath={`url(#${CLIP_ID})`}>
          <text className={styles.state} x={12} y={43}>{[label, time].filter(Boolean).join(" · ")}</text>
          {reason && <text className={styles.reason} x={12} y={57}>{cutReason(reason)}</text>}
        </g>
      </a>
    </g>
  );
});

const GraphEdge = memo(function GraphEdge({ path, done }: { path: string; done: boolean }) {
  return <path d={path} className={`${styles.edge} ${done ? styles.edgeDone : styles.edgeOpen}`} />;
});

function GraphHeading({ heading: h, shown, marked, onToggle }: {
  heading: PlacedHeading;
  shown: string | undefined;
  marked: boolean;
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
          aria-label={[`${h.bundle ? "Branches" : "Stages"} in ${h.parent.name}`, count, shown].filter(Boolean).join(", ")}
          title={[text, shown].filter(Boolean).join(": ")}
          onClick={() => onToggle(h.key)}
        >
          <ChevronDown size={13} aria-hidden="true" className={h.open ? styles.up : undefined} />
          <span className={styles.toggleText}>{shown ? `${text}: ${shown}` : text}</span>
        </button>
      </h3>
    </foreignObject>
  );
}

/**
 * PipelineGraph draws the stages of a run as one SVG at its native size. A wide
 * graph scrolls in its own box, and a move of the mark scrolls only that box.
 */
export function PipelineGraph({ layout, marked, onSelect, onToggle }: {
  layout: PipelineLayout;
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

  const headingsOf = new Map<string, PlacedHeading[]>();
  for (const h of layout.headings) {
    headingsOf.set(h.parent.id, [...(headingsOf.get(h.parent.id) ?? []), h]);
  }

  return (
    <div className={styles.scroll} ref={scrollRef}>
      <svg
        className={styles.graph}
        width={layout.width}
        height={layout.height}
        viewBox={`0 0 ${layout.width} ${layout.height}`}
        onClick={(e) => {
          // One handler for all nodes, so a node has no function prop.
          const id = (e.target as Element).closest<SVGAElement>("a[data-key]")?.dataset.key;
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
          const text = describeStage({ ...stage, reason: stage.error });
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
              text={shown ? `${text}. Stage in view: ${shown}` : text}
              marked={isMarked}
            />,
            ...(headingsOf.get(stage.id) ?? []).map((h) => (
              <GraphHeading
                key={h.key}
                heading={h}
                // A closed bundle names the stage below its marked trunk node.
                shown={h.key === markKey || (h.bundle && shown) ? marked?.shown : undefined}
                marked={h.key === markKey}
                onToggle={onToggle}
              />
            )),
          ];
        })}
      </svg>
    </div>
  );
}
