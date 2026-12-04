import { ApiError } from "../hooks/useApi";
import type { PreflightCheck } from "../types";

// isCheck reports whether v has the three string fields of a preflight check.
function isCheck(v: unknown): v is PreflightCheck {
  if (!v || typeof v !== "object") return false;
  const c = v as Record<string, unknown>;
  return typeof c.id === "string" && typeof c.status === "string" && typeof c.message === "string";
}

// parseChecks reads the preflight checks of a refused write. The BFF puts
// them in the JSON body of a 400. A refusal without checks yields an empty list.
export function parseChecks(e: unknown): PreflightCheck[] {
  if (!(e instanceof ApiError)) return [];
  const body = e.body;
  if (!body || typeof body !== "object" || !("checks" in body) || !Array.isArray(body.checks)) return [];
  return body.checks.filter(isCheck);
}

// refusalChecks lists the failed checks, then the warning checks. A passing
// check is dropped. Each group keeps the order of the server.
export function refusalChecks(e: unknown): PreflightCheck[] {
  const checks = parseChecks(e);
  const fails = checks.filter((c) => c.status === "fail");
  const warns = checks.filter((c) => c.status === "warn");
  return [...fails, ...warns];
}

// refusalText names the text that a refused write shows in a toast or a banner.
// A refusal with a failed check names the preflight failure. Any other API
// refusal shows the server text. A plain Error shows its own message.
export function refusalText(e: unknown): string {
  if (parseChecks(e).some((c) => c.status === "fail")) return "Preflight checks failed.";
  if (e instanceof ApiError) return e.serverMessage || e.message;
  return e instanceof Error ? e.message : "unknown error";
}
