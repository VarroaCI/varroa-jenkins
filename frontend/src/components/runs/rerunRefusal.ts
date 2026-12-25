const RERUN_REFUSAL_SENTENCES: Record<string, string> = {
  "masked-parameter":
    "Varroa does not store the value of a password parameter, so it cannot repeat this build. " +
    "Enter the value again: use the Run button of the job, or varroactl run with the --param flag.",
  "cut-parameter":
    "Varroa stored only the start of a long parameter value, so it cannot repeat this build. " +
    "Start the job again and give the full value.",
};

/**
 * rerunRefusalText is the sentence of a run's rerunRefusal reason. It returns
 * undefined for a run that Varroa can repeat. The fallback covers a reason
 * that a newer BFF adds.
 */
export function rerunRefusalText(reason?: string): string | undefined {
  if (!reason) return undefined;
  return RERUN_REFUSAL_SENTENCES[reason] ?? `Varroa cannot repeat this build: ${reason}.`;
}
