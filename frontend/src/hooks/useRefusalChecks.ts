import { useCallback, useState } from "react";
import { refusalChecks } from "../lib/preflightRefusal";
import type { PreflightCheck } from "../types";

const NONE: PreflightCheck[] = [];

// useRefusalChecks holds the failed and warning checks of the last refused
// controller write for one scope. The scope names the object that the surface
// writes. The checks show only while the scope is the scope of the refusal.
export function useRefusalChecks(scope: string) {
  const [held, setHeld] = useState<{ scope: string; checks: PreflightCheck[] } | null>(null);
  const record = useCallback((e: unknown, at: string = scope): boolean => {
    const checks = refusalChecks(e);
    setHeld(checks.length > 0 ? { scope: at, checks } : null);
    return checks.length > 0;
  }, [scope]);
  const clear = useCallback(() => setHeld(null), []);
  return { checks: held !== null && held.scope === scope ? held.checks : NONE, record, clear };
}
