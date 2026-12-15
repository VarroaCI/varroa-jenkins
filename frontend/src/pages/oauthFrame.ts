/** FRAMED_TEXT is the one text that a framed consent or error page shows. */
export const FRAMED_TEXT = "This page cannot be shown inside another page. Open it in its own tab.";

/**
 * isFramed reports whether the page runs inside another page. A comparison
 * that throws counts as framed.
 */
export function isFramed(): boolean {
  try {
    return window.self !== window.top;
  } catch {
    return true;
  }
}
