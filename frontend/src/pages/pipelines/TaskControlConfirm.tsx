import { useEffect, useRef } from "react";
import { Button } from "../../components/Button";
import { plural } from "../../lib/plural";
import type { RunAgentTask } from "../../types";
import { liveTaskCounts, NEW_TASK_RUNS } from "./runTasks";
import styles from "./TenantTaskRunDialog.module.css";

export interface TaskControlConfirmProps {
  control: "cancel" | "rerun";
  entries: readonly RunAgentTask[];
  onConfirm: () => void;
  onClose: () => void;
}

/** The text of a control when the present record has no task run for it. */
const PLAIN = { cancel: "The cancel stops the build.", rerun: "A new build starts." };

/** cancelText says what a cancel does to each live task run. An entry with no wait mode gets no count. */
function cancelText(entries: readonly RunAgentTask[]): string[] {
  const { waited, started, unknown } = liveTaskCounts(entries);
  return [
    waited > 0 && `${plural(waited, "waited task run is", "waited task runs are")} cancelled.`,
    started > 0 && `${plural(started, "started task run continues", "started task runs continue")}.`,
    unknown > 0 && "The cancel is also requested for each other task run that the build waits for.",
  ].filter((t) => t !== false);
}

/** TaskControlConfirm asks before a control that changes the task runs of the build. */
export function TaskControlConfirm({ control, entries, onConfirm, onClose }: TaskControlConfirmProps) {
  const cancel = control === "cancel";
  // The record can change while the dialog is open, so the text is always of the present entries.
  const taskText = cancel ? cancelText(entries) : entries.length > 0 ? [NEW_TASK_RUNS] : [];
  const lines = taskText.length > 0 ? taskText : [PLAIN[control]];
  const dialogRef = useRef<HTMLDivElement>(null);
  // The focus goes back to the control that opened the dialog.
  useEffect(() => {
    const opener = document.activeElement;
    dialogRef.current?.querySelector("button")?.focus();
    return () => {
      if (opener instanceof HTMLElement) opener.focus();
    };
  }, []);

  return (
    <div className={styles.overlay}>
      <div
        ref={dialogRef}
        className={styles.dialog}
        role="alertdialog"
        aria-modal="true"
        aria-labelledby="task-control-title"
        aria-describedby="task-control-text"
        onKeyDown={(e) => {
          // The single keys of the page do not act behind the dialog.
          e.stopPropagation();
          if (e.key === "Escape") onClose();
          if (e.key !== "Tab") return;
          const buttons = Array.from(dialogRef.current?.querySelectorAll("button") ?? []);
          const edge = e.shiftKey ? 0 : buttons.length - 1;
          if (document.activeElement !== buttons[edge]) return;
          e.preventDefault();
          buttons[buttons.length - 1 - edge].focus();
        }}
      >
        <h2 id="task-control-title" className={styles.title}>{cancel ? "Cancel this build" : "Re-run this build"}</h2>
        <div id="task-control-text">
          {lines.map((t) => <p key={t} className={styles.line}>{t}</p>)}
        </div>
        <div className={styles.actions}>
          <Button variant="ghost" onClick={onClose}>Back</Button>
          <Button variant="primary" onClick={onConfirm}>{cancel ? "Cancel build" : "Re-run"}</Button>
        </div>
      </div>
    </div>
  );
}
