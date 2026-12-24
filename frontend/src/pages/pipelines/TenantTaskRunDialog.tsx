// TenantTaskRunDialog asks for the inputs of a manual run of an agent task, and
// it starts the run. Each input is optional. A refusal keeps the dialog open, so
// the typed text stays.
import { useEffect, useRef, useState } from "react";
import { useMutation } from "@tanstack/react-query";
import { runAgentTask } from "../../api/client";
import { Button } from "../../components/Button";
import type { AgentTask } from "../../types/agentTask";
import { runInputs, type InputRow } from "./agentTaskInputs";
import { refusalText } from "./agentTaskText";
import styles from "./TenantTaskRunDialog.module.css";

export interface TenantTaskRunDialogProps {
  task: AgentTask;
  onClose: () => void;
  /** Called with the request id of the accepted start. */
  onStarted: (requestId: string) => void;
  /** With a number, the start asks for changes of that pull request of the task. */
  pullRequest?: number;
}

/** TenantTaskRunDialog renders the dialog of Run now. */
export function TenantTaskRunDialog({ task, onClose, onStarted, pullRequest }: TenantTaskRunDialogProps) {
  const [request, setRequest] = useState("");
  const [rows, setRows] = useState<InputRow[]>([]);
  const nextId = useRef(0);
  const addRef = useRef<HTMLButtonElement>(null);
  const { inputs, problem } = runInputs(request, rows);
  const start = useMutation({
    mutationFn: () => runAgentTask(
      task.tenant,
      task.name,
      pullRequest === undefined ? inputs && { inputs } : { ...(inputs && { inputs }), pullRequest },
    ),
    onSuccess: (res) => onStarted(res.requestId),
  });
  const { isPending } = start;

  // Escape closes the dialog. A press beside the dialog does not, because it would drop the typed text.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape" && !isPending) onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose, isPending]);

  const change = (id: number, part: Partial<InputRow>) => setRows((all) => all.map((r) => (r.id === id ? { ...r, ...part } : r)));
  const remove = (id: number) => {
    setRows((all) => all.filter((r) => r.id !== id));
    addRef.current?.focus();
  };

  return (
    <div className={styles.overlay}>
      <div className={styles.dialog} role="dialog" aria-modal="true" aria-labelledby="run-task-title">
        <h2 id="run-task-title" className={styles.title}>
          {pullRequest === undefined ? `Run ${task.name}` : `Ask for changes of pull request #${pullRequest}`}
        </h2>
        <div className={styles.field}>
          <label htmlFor="run-task-request">Request</label>
          <textarea
            id="run-task-request"
            aria-describedby="run-task-request-hint"
            rows={7}
            value={request}
            onChange={(e) => setRequest(e.target.value)}
            autoFocus
          />
          <p id="run-task-request-hint" className={styles.hint}>
            Optional. The command can read this text from <code>inputs.prompt</code> of the task file.
          </p>
        </div>
        <details className={styles.more}>
          <summary>More inputs{rows.length > 0 && ` (${rows.length})`}</summary>
          <div className={styles.rows}>
            {rows.map((r, i) => (
              <div key={r.id} className={styles.row}>
                <input
                  aria-label={`Key of input ${i + 1}`}
                  placeholder="Key"
                  autoComplete="off"
                  autoCapitalize="none"
                  spellCheck={false}
                  value={r.key}
                  onChange={(e) => change(r.id, { key: e.target.value })}
                  autoFocus
                />
                <input
                  aria-label={`Value of input ${i + 1}`}
                  placeholder="Value"
                  autoComplete="off"
                  value={r.value}
                  onChange={(e) => change(r.id, { value: e.target.value })}
                />
                <Button size="sm" variant="ghost" aria-label={`Remove input ${i + 1}`} onClick={() => remove(r.id)}>×</Button>
              </div>
            ))}
            <Button
              ref={addRef}
              size="sm"
              className={styles.add}
              onClick={() => setRows((all) => [...all, { id: nextId.current++, key: "", value: "" }])}
            >
              Add input
            </Button>
          </div>
        </details>
        {problem && <p role="status" className={styles.problem}>{problem}</p>}
        {start.isError && <p role="alert" className={styles.problem}>{refusalText(start.error, "The start was refused.")}</p>}
        <div className={styles.actions}>
          <Button variant="ghost" disabled={isPending} onClick={onClose}>Cancel</Button>
          <Button variant="primary" disabled={isPending || problem !== undefined} onClick={() => start.mutate()}>
            {isPending ? "Starting…" : pullRequest === undefined ? "Start run" : "Ask"}
          </Button>
        </div>
      </div>
    </div>
  );
}
