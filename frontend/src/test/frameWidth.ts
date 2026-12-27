import { act } from "@testing-library/react";
import { vi } from "vitest";

/**
 * Stubs ResizeObserver and gives the column of the build page a width, because
 * each element has the width 0 in jsdom. Answers a function that changes the
 * width. The caller removes the stub with vi.unstubAllGlobals.
 */
export function stubFrameWidth(initial: number): (width: number) => void {
  let width = initial;
  const reports = new Set<() => void>();
  vi.stubGlobal(
    "ResizeObserver",
    class {
      private own: (() => void)[] = [];
      constructor(private callback: ResizeObserverCallback) {}
      observe(target: Element) {
        if (!target.className.includes("column")) return;
        const report = () =>
          this.callback([{ target, contentRect: { width } } as unknown as ResizeObserverEntry], this as ResizeObserver);
        this.own.push(report);
        reports.add(report);
        report();
      }
      unobserve() {}
      disconnect() {
        for (const r of this.own) reports.delete(r);
      }
    },
  );
  return (next) => {
    width = next;
    act(() => reports.forEach((r) => r()));
  };
}
