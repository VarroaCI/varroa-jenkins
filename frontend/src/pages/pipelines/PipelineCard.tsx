import { useImperativeHandle, useLayoutEffect, useMemo, useRef, useState, type Ref } from "react";
import { Button } from "../../components/Button";
import { Card } from "../../components/Card";
import { plural } from "../../lib/plural";
import type { RunAgentTask } from "../../types";
import { formatDuration } from "./JobTree";
import { PipelineGraph } from "./PipelineGraph";
import { enclosuresOf, layoutPipeline, markOf, openWith, stageOfKey } from "./pipelineLayout";
import { hiddenByControl } from "./runTasks";
import { StageList, useStages } from "./StageFrame";
import { timeSpan } from "./stageTree";
import { TaskPanel } from "./TaskPanel";
import { TasksOutsideStage, type TasksOutsideStageHandle } from "./TasksOutsideStage";
import type { TaskApproval } from "./useTaskApprovals";
import styles from "./PipelineCard.module.css";

const NONE: ReadonlySet<string> = new Set();
const NO_APPROVALS: readonly TaskApproval[] = [];

export interface PipelineCardHandle {
  /** Opens the detail panel of the stage in the address, when the stage and its task run exist. It moves no log. */
  openStage: (stageId: string) => void;
  /** Closes the panel that openStage opened. A panel that a person opened stays. */
  leaveStage: () => void;
  /** Drops a stage of the address that did not arrive. An open panel stays. */
  dropAwaitedStage: () => void;
  /** Selects the node of an entry, or moves to the entry when no node holds it. */
  showTask: (entry: RunAgentTask) => void;
}

/**
 * PipelineCard shows the stages of the run as a graph or as a list. A narrow
 * frame always shows the list. Both forms call the same onSelect.
 */
export function PipelineCard({ onSelect, skipTo, approvals = NO_APPROVALS, ref }: {
  onSelect: (stageId: string) => void;
  /** The DOM id of the element after the card that the skip link moves the focus to. */
  skipTo: string;
  /** The waiting approvals of the task runs. */
  approvals?: readonly TaskApproval[];
  ref?: Ref<PipelineCardHandle>;
}) {
  const { tree, marked, narrow, reveal, tasks, hanging } = useStages();
  const [listChosen, setListChosen] = useState(false);
  const [open, setOpen] = useState(NONE);
  // The marked stage that a control held when a person closed it, by the key of
  // the control. The control stays closed for that stage alone.
  const [closedFor, setClosedFor] = useState<ReadonlyMap<string, string>>(() => new Map());
  const showList = narrow || listChosen;

  // The mark opens each closed bundle and list around it one time. The value
  // changes when the mark moves or when a record puts the stage in another
  // place. A control that a person closed opens for another stage in it only.
  const enclosures = useMemo(() => enclosuresOf(tree, marked), [tree, marked]);
  const place = [marked?.id, ...enclosures.map((e) => e.key)].join(" ");
  const [openedFor, setOpenedFor] = useState("");
  if (place !== openedFor) {
    setOpenedFor(place);
    const opening = enclosures.map((e) => e.key).filter((key) => closedFor.get(key) !== marked?.id);
    setOpen(openWith(open, opening));
    if (opening.some((key) => closedFor.has(key))) {
      setClosedFor(new Map([...closedFor].filter(([key]) => !opening.includes(key))));
    }
  }

  // The stage of the open detail panel. Only a selection sets it, never a move of the mark.
  const [panelStage, setPanelStage] = useState<string | null>(null);
  // The stage of the address waits here until its task run exists. It opens the panel one time.
  const [awaited, setAwaited] = useState<string | null>(null);
  const [byAddress, setByAddress] = useState(false);
  const taskNode = (stageId: string) => {
    const node = tree.owner.get(stageId);
    return node && tasks.byStage.has(node.id) ? node.id : null;
  };
  const arrived = awaited === null ? null : taskNode(awaited);
  if (arrived !== null) {
    setAwaited(null);
    setPanelStage(arrived);
  } else if (panelStage !== null && taskNode(panelStage) === null) {
    setPanelStage(null);
  }
  const panelNode = panelStage === null ? undefined : tree.owner.get(panelStage);
  const panelEntries = panelNode && tasks.byStage.get(panelNode.id);
  const panelOf = panelEntries ? panelNode : undefined;

  // The panel opens each closed control around its node one time. A control that
  // closes after that closes the panel. The list hides no node behind a control.
  const panelEnclosures = panelOf && !showList ? enclosuresOf(tree, panelOf).map((e) => e.key) : [];
  const panelPlace = panelOf && !showList ? [panelOf.id, ...panelEnclosures].join(" ") : "";
  const [panelOpenedFor, setPanelOpenedFor] = useState("");
  if (panelPlace !== panelOpenedFor) {
    setPanelOpenedFor(panelPlace);
    setOpen((now) => openWith(now, panelEnclosures));
  } else if (panelEnclosures.some((key) => !open.has(key))) {
    setPanelStage(null);
  }

  const show = (panel: string | null, address: string | null) => {
    setPanelStage(panel);
    setAwaited(address);
    setByAddress(address !== null);
  };
  const select = (stageId: string) => {
    show(taskNode(stageId), null);
    onSelect(stageId);
  };
  const outsideRef = useRef<TasksOutsideStageHandle>(null);
  useImperativeHandle(ref, () => ({
    openStage: (stageId) => show(null, stageId),
    leaveStage: () => show(byAddress ? null : panelStage, null),
    dropAwaitedStage: () => setAwaited(null),
    showTask: (entry) => {
      const node = tree.owner.get(entry.stageId);
      if (node) select(node.id);
      else outsideRef.current?.show(entry);
    },
  }));

  const layout = useMemo(() => layoutPipeline(tree, open), [tree, open]);
  const toggle = (key: string) => {
    const closed = new Map(closedFor);
    closed.delete(key);
    if (open.has(key)) {
      if (marked && enclosures.some((e) => e.key === key)) closed.set(key, marked.id);
      setOpen(new Set([...open].filter((k) => k !== key)));
    } else {
      setOpen(openWith(open, [key]));
    }
    setClosedFor(closed);
  };

  const hidden = useMemo(() => hiddenByControl(tasks, tree, open), [tasks, tree, open]);

  // A move of the mark can close the bundle that holds the focus, or the bundle
  // of the panel that holds it. The focus then goes to the control of that
  // bundle, not to the body. A record can also remove the stage, its panel, or the
  // attempt that the panel showed. The focus then goes to the node, to the marked
  // stage, or to the element after the card.
  const navRef = useRef<HTMLElement>(null);
  const focusedRef = useRef<{ key: string; element: Element } | undefined>(undefined);
  useLayoutEffect(() => {
    const at = focusedRef.current;
    if (!at || at.element.isConnected || document.activeElement !== document.body) return;
    focusedRef.current = undefined;
    const closed = enclosuresOf(tree, tree.owner.get(stageOfKey(at.key))).find((e) => !open.has(e.key));
    const controls = Array.from(navRef.current?.querySelectorAll<HTMLElement>("[data-key]") ?? []);
    const control = controls.find((c) => c.dataset.key === closed?.key)
      ?? controls.find((c) => c.dataset.key === at.key)
      ?? navRef.current?.querySelector<HTMLElement>("[aria-current]")
      ?? document.getElementById(skipTo);
    control?.focus({ preventScroll: true });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, tree, panelEntries]);

  const closePanel = () => {
    const opener = Array.from(navRef.current?.querySelectorAll<HTMLElement | SVGElement>("[data-key]") ?? [])
      .find((el) => el.dataset.key === panelOf?.id);
    setPanelStage(null);
    opener?.focus({ preventScroll: true });
  };
  const panel = panelOf && panelEntries && (
    <TaskPanel entries={panelEntries} approvals={approvals} node={panelOf} onClose={closePanel} />
  );

  const empty = tree.nodes.length === 0;
  const span = timeSpan(tree.flat.map((f) => f.node));
  return (
    <Card
      title={<h2 className={styles.title}>Pipeline</h2>}
      headerRight={
        !empty && (
          <div className={styles.side}>
            <span>{[plural(tree.nodes.length, "stage", "stages"), span && formatDuration(span.duration)].filter(Boolean).join(" · ")}</span>
            {!narrow && (
              <Button variant="ghost" size="sm" onClick={() => setListChosen(!listChosen)}>
                {listChosen ? "Show graph" : "Show list"}
              </Button>
            )}
          </div>
        )
      }
    >
      {!empty && (
        <a
          className={styles.skip}
          href={`#${skipTo}`}
          onClick={(e) => {
            e.preventDefault();
            document.getElementById(skipTo)?.focus();
          }}
        >
          Skip the stages
        </a>
      )}
      <nav
        ref={navRef}
        className={styles.stages}
        aria-label="Stages"
        onFocus={(e) => {
          const target = e.target as HTMLElement | SVGElement;
          const key = target.closest<HTMLElement>("[data-panel]")?.dataset.panel ?? target.dataset.key;
          focusedRef.current = key === undefined ? undefined : { key, element: target };
        }}
        onBlur={(e) => {
          if (e.relatedTarget) focusedRef.current = undefined;
        }}
      >
        {empty ? (
          <p className={styles.empty}>This run has no stages.</p>
        ) : showList ? (
          <StageList
            tree={tree}
            tasks={tasks}
            hanging={hanging}
            current={marked}
            reveal={reveal}
            panelOf={panelOf}
            panel={panel}
            onPanelHidden={() => setPanelStage(null)}
            onSelect={select}
          />
        ) : (
          <>
            <PipelineGraph
              layout={layout}
              tasks={tasks}
              hanging={hanging}
              hidden={hidden}
              panelOf={panelOf?.id}
              marked={markOf(enclosures, open, marked)}
              onSelect={select}
              onToggle={toggle}
            />
            {panel}
          </>
        )}
      </nav>
      <TasksOutsideStage ref={outsideRef} entries={tasks.outside} approvals={approvals} />
    </Card>
  );
}
