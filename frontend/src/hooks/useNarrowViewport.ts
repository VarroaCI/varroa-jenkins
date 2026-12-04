import { useEffect, useState } from "react";

/** NARROW_QUERY is the shell's single phone breakpoint. */
export const NARROW_QUERY = "(max-width: 639.98px)";

/** AREA_STRIP_QUERY is the range where an area sub-nav is a strip above the content. It ends where DOCKED_QUERY starts. */
export const AREA_STRIP_QUERY = "(max-width: 1023.98px)";

/** useNarrowViewport reports whether the viewport matches `query`, which defaults to NARROW_QUERY. It is false where matchMedia is missing. */
export function useNarrowViewport(query: string = NARROW_QUERY): boolean {
  const [narrow, setNarrow] = useState<boolean>(() => matches(query));
  useEffect(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") return;
    const mql = window.matchMedia(query);
    const onChange = () => setNarrow(mql.matches);
    onChange();
    mql.addEventListener?.("change", onChange);
    return () => mql.removeEventListener?.("change", onChange);
  }, [query]);
  return narrow;
}

function matches(query: string): boolean {
  if (typeof window === "undefined" || typeof window.matchMedia !== "function") return false;
  return window.matchMedia(query).matches;
}
