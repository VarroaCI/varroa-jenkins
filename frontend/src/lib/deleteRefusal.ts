import { ApiError } from "../hooks/useApi";

/** isMissingOnDelete reports a delete that the BFF refused because the object does not exist. */
export function isMissingOnDelete(e: unknown): boolean {
  return e instanceof ApiError && e.status === 404;
}

/**
 * deleteRefusalText returns the text that a page shows for a refused delete.
 * A 404 names the object that does not exist. Any other refusal keeps the
 * message of the error.
 */
export function deleteRefusalText(e: unknown, label: string, name: string): string {
  if (isMissingOnDelete(e)) return `${label} "${name}" does not exist. Another user or process deleted it.`;
  return e instanceof Error ? e.message : "Failed to delete";
}
