import { useImperativeHandle, useRef, type Ref } from "react";
import type { RunAgentTask } from "../../types";
import { entryKey } from "./runTasks";
import { TaskRunBlock } from "./TaskPanel";
import type { TaskApproval } from "./useTaskApprovals";
import styles from "./PipelineCard.module.css";

export interface TasksOutsideStageHandle {
  /** Moves the view and the focus to one entry. */
  show: (entry: RunAgentTask) => void;
}

/** TasksOutsideStage lists the task runs whose stage the record does not hold. */
export function TasksOutsideStage({ entries, approvals, ref }: {
  entries: readonly RunAgentTask[];
  approvals: readonly TaskApproval[];
  ref?: Ref<TasksOutsideStageHandle>;
}) {
  const items = useRef(new Map<string, HTMLLIElement>());
  useImperativeHandle(ref, () => ({
    show: (entry) => {
      const item = items.current.get(entryKey(entry));
      item?.scrollIntoView?.({ block: "nearest" });
      item?.focus({ preventScroll: true });
    },
  }), []);
  if (entries.length === 0) return null;
  return (
    <section className={styles.outside} aria-labelledby="tasks-outside-a-stage">
      <h3 id="tasks-outside-a-stage" className={styles.outsideTitle}>Tasks outside a stage</h3>
      <ul className={styles.outsideList}>
        {entries.map((e) => (
          <li
            key={entryKey(e)}
            tabIndex={-1}
            ref={(el) => {
              if (el) items.current.set(entryKey(e), el);
              else items.current.delete(entryKey(e));
            }}
          >
            <TaskRunBlock entry={e} approvals={approvals} />
          </li>
        ))}
      </ul>
    </section>
  );
}
