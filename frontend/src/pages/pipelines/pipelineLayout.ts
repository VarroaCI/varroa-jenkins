import { flattenStages, type StageNode, type StageTree } from "./stageTree";

/** A run with more stages than this draws its trunk, with at most one open bundle. */
export const TRUNK_ONLY_ABOVE = 200;
/** A frame narrower than this shows the list in place of the graph. */
export const NARROW_FRAME_PX = 640;

export const NODE_WIDTH = 208;
export const NODE_HEIGHT = 64;
/** The distance from the edge of a running node to the outside of its ring. */
export const RING = 5;
export const HEADING_HEIGHT = 26;

/** Holds the ring of an outer node inside the drawing. */
const PAD = 8;
const COLUMN_GAP = 40;
const ROW_GAP = 14;
const HEADING_GAP = 6;
const INDENT = 16;

/** The box of a task run that hangs below its node. It has the width of a node. */
export const HANG_HEIGHT = 42;
const HANG_DROP = 18;
const HANG_GAP = 8;
/** The dashed line is this far from the left edge of the box. */
const HANG_INSET = 14;

const BUNDLE = "bundle:";
const LIST = "list:";

export interface PlacedNode {
  stage: StageNode;
  x: number;
  y: number;
  /** The left edge of the column: a trunk stage with its list, or a stack of branches. */
  column: number;
}

/** The disclosure control of a nested list, or of a bundle in the trunk form. */
export interface PlacedHeading {
  /** The key that the open set holds. It never equals a stage id. */
  key: string;
  /** The stage whose nested stages or branches the control shows. */
  parent: StageNode;
  bundle: boolean;
  /** The stages of the list, or the branches of the bundle. */
  count: number;
  open: boolean;
  x: number;
  y: number;
  column: number;
}

export interface PlacedEdge {
  key: string;
  path: string;
  /** True for a connector into a completed stage. */
  done: boolean;
}

export interface PipelineLayout {
  /** The visible nodes, in tab order. */
  nodes: PlacedNode[];
  edges: PlacedEdge[];
  headings: PlacedHeading[];
  width: number;
  height: number;
  trunkOnly: boolean;
}

/** The stage of a data-key: a stage id, or the parent that the key of a heading names. */
export const stageOfKey = (key: string) => key.replace(/^(bundle|list):/, "");

const isTrunkOnly = (tree: StageTree) => tree.owner.size > TRUNK_ONLY_ABOVE;

function isCompleted({ status, code }: StageNode): boolean {
  return !status.running && !status.notRun && code !== "PAUSED";
}

/**
 * Lays out the stages from left to right. A top-level stage sits on the trunk,
 * and its parallel branches stack at the next position. Each other nested stage
 * goes to an indented list below its parent. open holds the keys of the open
 * headings.
 */
export function layoutPipeline(tree: StageTree, open: ReadonlySet<string>): PipelineLayout {
  const trunkOnly = isTrunkOnly(tree);
  const nodes: PlacedNode[] = [];
  const headings: PlacedHeading[] = [];
  const links: { from: PlacedNode; to: PlacedNode; bend: number }[] = [];

  /** Places a node, its headings, and its open list. Answers the edges of that block. */
  const place = (stage: StageNode, x: number, y: number, trunk: boolean, column = x) => {
    const node: PlacedNode = { stage, x, y, column };
    nodes.push(node);
    let bottom = y + NODE_HEIGHT;
    let right = x + NODE_WIDTH;
    const heading = (prefix: string, count: number): boolean => {
      const key = prefix + stage.id;
      const isOpen = open.has(key);
      headings.push({
        key, parent: stage, bundle: prefix === BUNDLE, count, open: isOpen, x, y: bottom + HEADING_GAP, column,
      });
      bottom += HEADING_GAP + HEADING_HEIGHT;
      return isOpen;
    };
    const branches = trunk ? stage.children.filter((c) => c.parallel) : [];
    const nested = trunk ? stage.children.filter((c) => !c.parallel) : stage.children;
    const bundleOpen = branches.length > 0 && (!trunkOnly || heading(BUNDLE, branches.length));
    if (nested.length > 0 && heading(LIST, flattenStages(nested).length)) {
      for (const child of nested) {
        const block = place(child, x + INDENT, bottom + ROW_GAP, false, column);
        bottom = block.bottom;
        right = Math.max(right, block.right);
      }
    }
    return { node, bottom, right, branches: bundleOpen ? branches : [] };
  };

  // The trunk runs along y = 0 until the last step moves the drawing into view.
  let x = PAD;
  let exits: { node: PlacedNode; right: number }[] = [];
  for (const stage of tree.nodes) {
    const trunk = place(stage, x, -NODE_HEIGHT / 2, true);
    for (const e of exits) links.push({ from: e.node, to: trunk.node, bend: e.right });
    exits = [{ node: trunk.node, right: trunk.right }];
    x = trunk.right + COLUMN_GAP;
    if (trunk.branches.length === 0) continue;

    const firstNode = nodes.length;
    const firstHeading = headings.length;
    let y = 0;
    const blocks = trunk.branches.map((branch) => {
      const block = place(branch, x, y, false);
      y = block.bottom + ROW_GAP;
      return block;
    });
    // The middle branch sits on the trunk line, also below a branch with a long list.
    const middle = (blocks.length - 1) / 2;
    const line = (blocks[Math.floor(middle)].node.y + blocks[Math.ceil(middle)].node.y + NODE_HEIGHT) / 2;
    for (const n of nodes.slice(firstNode)) n.y -= line;
    for (const h of headings.slice(firstHeading)) h.y -= line;

    const right = Math.max(...blocks.map((b) => b.right));
    for (const b of blocks) links.push({ from: trunk.node, to: b.node, bend: trunk.right });
    exits = blocks.map((b) => ({ node: b.node, right }));
    x = right + COLUMN_GAP;
  }

  let top = 0;
  let bottom = 0;
  for (const n of nodes) {
    top = Math.min(top, n.y);
    bottom = Math.max(bottom, n.y + NODE_HEIGHT);
  }
  for (const h of headings) bottom = Math.max(bottom, h.y + HEADING_HEIGHT);
  const shift = PAD - top;
  for (const n of nodes) n.y += shift;
  for (const h of headings) h.y += shift;

  const edges = links.map(({ from, to, bend }): PlacedEdge => {
    const y1 = from.y + NODE_HEIGHT / 2;
    const y2 = to.y + NODE_HEIGHT / 2;
    const mid = (bend + to.x) / 2;
    return {
      key: `${from.stage.id}>${to.stage.id}`,
      path: `M${from.x + NODE_WIDTH} ${y1}H${bend}C${mid} ${y1} ${mid} ${y2} ${to.x} ${y2}`,
      done: isCompleted(to.stage),
    };
  });
  return {
    nodes,
    edges,
    headings,
    width: nodes.length > 0 ? x - COLUMN_GAP + PAD : 0,
    height: nodes.length > 0 ? bottom + shift + PAD : 0,
    trunkOnly,
  };
}

/** A task run that hangs below the node of its stage. */
export interface PlacedHang {
  stage: StageNode;
  /** The position of the task run in the list of its stage. */
  index: number;
  x: number;
  y: number;
  /** The dashed line to the box. */
  path: string;
  /** True when another element is between the node and the box. The box then names its stage. */
  apart: boolean;
}

/**
 * Places the task runs that hang, below the column of their node. No node moves:
 * only the drawing gets higher. counts holds the number of task runs by stage id.
 */
export function layoutHanging(
  { nodes, headings, height }: PipelineLayout,
  counts: ReadonlyMap<string, number>,
): { hangs: PlacedHang[]; height: number } {
  const hangs: PlacedHang[] = [];
  if (counts.size === 0) return { hangs, height };
  const bottoms = new Map<number, number>();
  const extend = (column: number, bottom: number) => bottoms.set(column, Math.max(bottom, bottoms.get(column) ?? 0));
  for (const n of nodes) extend(n.column, n.y + NODE_HEIGHT);
  for (const h of headings) extend(h.column, h.y + HEADING_HEIGHT);

  const holders = nodes.filter((n) => counts.has(n.stage.id));
  const isLast = (n: PlacedNode) => n.y + NODE_HEIGHT === bottoms.get(n.column);
  // The last node of a column comes first, so its line is straight.
  const last = new Set(holders.filter(isLast));
  for (const node of [...last, ...holders.filter((n) => !last.has(n))]) {
    const { stage, column } = node;
    const apart = !last.has(node);
    const x = apart ? column : node.x;
    // The connectors are beside the column, so each line stays below it. A line that does not
    // start at its node starts below a gap, because the element above it is not its stage.
    let from = bottoms.get(column)! + (apart ? HANG_GAP : 0);
    for (let index = 0; index < counts.get(stage.id)!; index++) {
      const y = from + (index === 0 ? HANG_DROP : HANG_GAP);
      hangs.push({ stage, index, x, y, path: `M${x + HANG_INSET} ${from}V${y}`, apart });
      from = y + HANG_HEIGHT;
      bottoms.set(column, from);
    }
  }
  return { hangs, height: Math.max(height, ...hangs.map((h) => h.y + HANG_HEIGHT + PAD)) };
}

/** One bundle or nested list around a stage. */
export interface Enclosure {
  key: string;
  parent: StageNode;
  bundle: boolean;
}

/** Lists what can hide a stage in the graph, the outermost first. */
export function enclosuresOf(tree: StageTree, stage: StageNode | undefined): Enclosure[] {
  if (!stage) return [];
  const trunkOnly = isTrunkOnly(tree);
  const find = (list: readonly StageNode[], parent?: StageNode, onTrunk = false): Enclosure[] | undefined => {
    for (const node of list) {
      const below = node === stage ? [] : find(node.children, node, !parent);
      if (!below) continue;
      if (!parent) return below;
      const bundle = onTrunk && node.parallel;
      if (bundle && !trunkOnly) return below;
      return [{ key: (bundle ? BUNDLE : LIST) + parent.id, parent, bundle }, ...below];
    }
    return undefined;
  };
  return find(tree.nodes) ?? [];
}

/** Adds keys to the open set. An opened bundle closes the bundle that was open. */
export function openWith(open: ReadonlySet<string>, keys: readonly string[]): ReadonlySet<string> {
  const next = new Set(open);
  for (const key of keys) {
    if (key.startsWith(BUNDLE)) {
      for (const k of open) if (k !== key && k.startsWith(BUNDLE)) next.delete(k);
    }
    next.add(key);
  }
  return next;
}

/** The element of the graph that has the mark. */
export interface GraphMark {
  /** A stage id, or the key of a heading. */
  key: string;
  /** The name of the marked stage, when a closed bundle or heading hides it. */
  shown?: string;
}

/** A closed bundle gives the mark to its trunk node, and a closed list to its heading. */
export function markOf(
  enclosures: readonly Enclosure[],
  open: ReadonlySet<string>,
  stage: StageNode | undefined,
): GraphMark | undefined {
  if (!stage) return undefined;
  const closed = enclosures.find((e) => !open.has(e.key));
  if (!closed) return { key: stage.id };
  return { key: closed.bundle ? closed.parent.id : closed.key, shown: stage.name };
}
