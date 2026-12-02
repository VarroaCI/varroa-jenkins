import { useMutation } from "@tanstack/react-query";
import { restoreRunFailure } from "../../api/client";
import { Button } from "../../components/Button";
import { useToast } from "../../components/Toast";
import type { RunDismissal } from "../../types";
import styles from "./DismissedLine.module.css";

export interface DismissedLineProps {
  runId: string;
  dismissal: RunDismissal;
  /** Whether the caller may write the run's job. It gates the Undo action. */
  canWrite: boolean;
  /** Reads the run again after an undo. */
  onRestored: () => void;
}

/**
 * DismissedLine says who dismissed a failed run from the Needs attention list,
 * and when. A caller with write access gets Undo, which shows the job in the
 * list again.
 */
export function DismissedLine({ runId, dismissal, canWrite, onRestored }: DismissedLineProps) {
  const { toast } = useToast();
  const restore = useMutation({
    mutationFn: () => restoreRunFailure(runId),
    onSuccess: () => {
      toast("Failure shows in Needs attention again");
      onRestored();
    },
    onError: () => toast("Undo failed"),
  });
  return (
    <div className={styles.line}>
      <span className={styles.label}>Dismissed</span>
      <span>
        {`${dismissal.actor} dismissed this failure from Needs attention at ${new Date(dismissal.at).toLocaleString()}.`}
      </span>
      {canWrite && (
        <Button variant="ghost" size="sm" onClick={() => restore.mutate()} disabled={restore.isPending}>
          Undo
        </Button>
      )}
    </div>
  );
}
