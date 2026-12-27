import { useLayoutEffect, useMemo, useRef, useState } from "react";
import { Button } from "../../components/Button";
import { Card } from "../../components/Card";
import { plural } from "../../lib/plural";
import { formatDuration } from "./JobTree";
import { PipelineGraph } from "./PipelineGraph";
import { enclosuresOf, layoutPipeline, markOf, openWith, stageOfKey } from "./pipelineLayout";
import { StageList, useStages } from "./StageFrame";
import { timeSpan } from "./stageTree";
import styles from "./PipelineCard.module.css";

const NONE: ReadonlySet<string> = new Set();

/**
 * PipelineCard shows the stages of the run as a graph or as a list. A narrow
 * frame always shows the list. Both forms call the same onSelect.
 */
export function PipelineCard({ onSelect, skipTo }: {
  onSelect: (stageId: string) => void;
  /** The DOM id of the element after the card that the skip link moves the focus to. */
  skipTo: string;
}) {
  const { tree, marked, narrow, reveal } = useStages();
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

  // A move of the mark can close the bundle that holds the focus. The focus
  // then goes to the control of that bundle, not to the body.
  const navRef = useRef<HTMLElement>(null);
  const focusedRef = useRef<string | undefined>(undefined);
  useLayoutEffect(() => {
    const id = focusedRef.current;
    if (id === undefined || document.activeElement !== document.body) return;
    const closed = enclosuresOf(tree, tree.owner.get(stageOfKey(id))).find((e) => !open.has(e.key));
    if (!closed) return;
    focusedRef.current = undefined;
    const controls = navRef.current?.querySelectorAll<HTMLElement>("button[data-key]") ?? [];
    Array.from(controls).find((c) => c.dataset.key === closed.key)?.focus({ preventScroll: true });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open]);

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
          focusedRef.current = (e.target as HTMLElement | SVGElement).dataset.key;
        }}
        onBlur={(e) => {
          if (e.relatedTarget) focusedRef.current = undefined;
        }}
      >
        {empty ? (
          <p className={styles.empty}>This run has no stages.</p>
        ) : showList ? (
          <StageList tree={tree} current={marked} reveal={reveal} onSelect={onSelect} />
        ) : (
          <PipelineGraph
            layout={layout}
            marked={markOf(enclosures, open, marked)}
            onSelect={onSelect}
            onToggle={toggle}
          />
        )}
      </nav>
    </Card>
  );
}
