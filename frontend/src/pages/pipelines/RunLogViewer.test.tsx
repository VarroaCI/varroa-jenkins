import { createRef, useState, type Ref } from "react";
import type { RunStage } from "../../types";
import { afterEach, describe, expect, it, vi, beforeEach } from "vitest";
import { act, fireEvent, render, screen } from "@testing-library/react";
import {
  RunLogViewer,
  type RunLogViewerEvent,
  type RunLogViewerHandle,
  type RunLogViewerProps,
} from "./RunLogViewer";
import { PipelineCard } from "./PipelineCard";
import { StageFrame } from "./StageFrame";

// JSDOM has no real layout, so the virtualizer is mocked to render every row
// and to expose a spy for scrollToIndex — the same convention
// ActivityTimeline.test.tsx uses for this package.
const mockScrollToIndex = vi.fn();
// The row index at the top of the view, and the viewer's own scroll writer.
let firstRow = 0;
let writeScroll: (offset: number) => void = () => {};
vi.mock("@tanstack/react-virtual", () => ({
  elementScroll: (offset: number, _options: unknown, instance: { scrollElement: HTMLElement | null }) => {
    if (instance.scrollElement) instance.scrollElement.scrollTop = offset;
  },
  useVirtualizer: (opts: {
    count: number;
    estimateSize: (i: number) => number;
    getScrollElement: () => HTMLElement | null;
    scrollToFn: (offset: number, options: object, instance: unknown) => void;
  }) => {
    writeScroll = (offset) => opts.scrollToFn(offset, {}, { scrollElement: opts.getScrollElement() });
    const items: { key: number; index: number; start: number; size: number }[] = [];
    for (let i = 0; i < opts.count; i++) {
      items.push({ key: i, index: i, start: i * opts.estimateSize(i), size: opts.estimateSize(i) });
    }
    return {
      getVirtualItems: () => items,
      getTotalSize: () => opts.count * opts.estimateSize(0),
      scrollToIndex: mockScrollToIndex,
      scrollOffset: 0,
      getVirtualItemForOffset: () => items[firstRow],
      measureElement: () => {},
    };
  },
}));

beforeEach(() => {
  mockScrollToIndex.mockClear();
  firstRow = 0;
  window.location.hash = "";
});

/**
 * Stubs the viewer box as lying below the window's fold, so a jump that
 * brings the viewer into view calls scrollIntoView. JSDOM has no layout.
 */
function stubViewerBelowFold(): () => void {
  const original = HTMLElement.prototype.getBoundingClientRect;
  HTMLElement.prototype.getBoundingClientRect = function () {
    return { top: 900, bottom: 1300, left: 0, right: 0, width: 0, height: 400, x: 0, y: 900, toJSON() {} } as DOMRect;
  };
  return () => {
    HTMLElement.prototype.getBoundingClientRect = original;
  };
}

const metaFrame: RunLogViewerEvent = {
  type: "meta",
  data: { runId: "r1", chunkCount: 1, byteCount: 10, droppedBytes: 0, complete: true, status: "SUCCESS" },
};

function lineEvent(n: number, text: string, stageId?: string): RunLogViewerEvent {
  return { type: "line", data: { n, off: n * 10, ts: 1700000000000, text, stageId } };
}

function stageFrame(stageId: string, name: string): RunLogViewerEvent {
  return {
    type: "stage",
    data: { stageId, name, status: "SUCCESS", startOffset: 0, startLine: 0 },
  };
}

describe("RunLogViewer", () => {
  it("renders every line of one batch of frames, and applies the end frame of that batch", () => {
    render(
      <RunLogViewer
        runId="r1"
        runTerminal logFinalized={false}
        frames={[
          lineEvent(1, "one"),
          lineEvent(2, "two"),
          lineEvent(3, "three"),
          { type: "end", data: { result: "SUCCESS", logComplete: true } },
        ]}
        version={1}
      />,
    );

    expect(screen.getByText("one")).toBeInTheDocument();
    expect(screen.getByText("two")).toBeInTheDocument();
    expect(screen.getByText("three")).toBeInTheDocument();
    expect(screen.queryByText("The log is still being written.")).not.toBeInTheDocument();
  });

  it("keeps many line frames in order in one commit, with a stage header in its place", () => {
    render(
      <RunLogViewer
        runId="r1"
        runTerminal={false} logFinalized={false}
        frames={[
          lineEvent(1, "one"),
          lineEvent(2, "two"),
          { type: "stage", data: { stageId: "9", name: "Deploy", status: "IN_PROGRESS", startOffset: 200, startLine: 3 } },
          lineEvent(3, "three", "9"),
          lineEvent(4, "four", "9"),
        ]}
        version={1}
      />,
    );

    for (const text of ["one", "two", "three", "four"]) {
      expect(screen.getByText(text)).toBeInTheDocument();
    }

    // The mocked virtualizer renders every row, so the row elements give the
    // order the viewer committed: the two lines before the stage, then the
    // header, then the two lines after it.
    const order = Array.from(document.querySelectorAll("[data-index]")).map(
      (row) => row.firstElementChild?.id,
    );
    expect(order).toEqual(["L1", "L2", "stage-9", "L3", "L4"]);
  });

  it("applies the frames the page already holds when it mounts", () => {
    const frames = [lineEvent(1, "early"), lineEvent(2, "later")];
    const { unmount } = render(
      <RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={frames} version={2} />,
    );
    expect(screen.getByText("later")).toBeInTheDocument();
    unmount();

    // The page unmounts the viewer while another tab is active, so a mount
    // replays the frames the page kept.
    render(<RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={frames} version={2} />);
    expect(screen.getByText("early")).toBeInTheDocument();
    expect(screen.getByText("later")).toBeInTheDocument();
  });

  it("renders lines from the log stream", () => {
    const { rerender } = render(
      <RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={[]} version={0} />,
    );
    rerender(
      <RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={[lineEvent(1, "hello world")]} version={1} />,
    );
    expect(screen.getByText("hello world")).toBeInTheDocument();
  });

  it("turns follow off when the user scrolls up", () => {
    render(<RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={[]} version={0} />);
    const followBtn = screen.getByRole("button", { name: "Follow" });
    expect(followBtn).toHaveAttribute("aria-pressed", "true");

    const scroller = screen.getByLabelText("Console log");
    // Scroll down first, then up — only a decrease from the previous
    // position counts as "the user scrolled up".
    fireEvent.scroll(scroller, { target: { scrollTop: 200 } });
    expect(followBtn).toHaveAttribute("aria-pressed", "true");
    fireEvent.scroll(scroller, { target: { scrollTop: 100 } });
    expect(followBtn).toHaveAttribute("aria-pressed", "false");
  });

  it("scrolls to and highlights a line permalink", () => {
    window.location.hash = "#L2";
    const { rerender } = render(
      <RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={[]} version={0} />,
    );
    rerender(
      <RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={[lineEvent(1, "first")]} version={1} />,
    );
    rerender(
      <RunLogViewer
        runId="r1"
        runTerminal={false} logFinalized={false}
        frames={[lineEvent(1, "first"), lineEvent(2, "second")]}
        version={2}
      />,
    );

    expect(mockScrollToIndex).toHaveBeenCalledWith(1, { align: "center" });
    const el = document.getElementById("L2");
    expect(el?.className).toMatch(/highlighted/);
  });

  it("turns follow off when a permalink resolves, so later rows do not pull the viewport to the end", () => {
    window.location.hash = "#L2";
    const { rerender } = render(
      <RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={[]} version={0} />,
    );
    const followBtn = screen.getByRole("button", { name: "Follow" });
    expect(followBtn).toHaveAttribute("aria-pressed", "true");
    rerender(
      <RunLogViewer
        runId="r1"
        runTerminal={false} logFinalized={false}
        frames={[lineEvent(1, "first"), lineEvent(2, "second")]}
        version={1}
      />,
    );
    expect(followBtn).toHaveAttribute("aria-pressed", "false");

    mockScrollToIndex.mockClear();
    rerender(
      <RunLogViewer
        runId="r1"
        runTerminal={false} logFinalized={false}
        frames={[lineEvent(1, "first"), lineEvent(2, "second"), lineEvent(3, "third")]}
        version={2}
      />,
    );
    expect(mockScrollToIndex).not.toHaveBeenCalledWith(2, { align: "end" });
  });

  it("shows the first-error control from the meta event and scrolls to it", () => {
    const meta: RunLogViewerEvent = {
      type: "meta",
      data: { runId: "r1", chunkCount: 1, byteCount: 10, droppedBytes: 0, complete: true, status: "SUCCESS", firstErrorLine: 3 },
    };
    const { rerender } = render(
      <RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={[]} version={0} />,
    );
    rerender(<RunLogViewer runId="r1" runTerminal={false} logFinalized={false} runResult="FAILURE" frames={[meta]} version={1} />);
    rerender(
      <RunLogViewer
        runId="r1"
        runTerminal={false} logFinalized={false} runResult="FAILURE"
        frames={[meta, lineEvent(3, "boom: error occurred")]}
        version={2}
      />,
    );

    const btn = screen.getByRole("button", { name: "First error · line 3" });
    fireEvent.click(btn);
    expect(mockScrollToIndex).toHaveBeenCalledWith(0, { align: "center" });
  });

  it.each(["FAILURE", "UNSTABLE", "ABORTED", "INTERRUPTED"])("shows the first-error control for a %s run", (result) => {
    const meta: RunLogViewerEvent = {
      type: "meta",
      data: { runId: "r1", chunkCount: 1, byteCount: 10, droppedBytes: 0, complete: true, status: "COMPLETED", firstErrorLine: 3 },
    };
    render(
      <RunLogViewer
        runId="r1"
        runTerminal logFinalized={false} runResult={result}
        frames={[meta, lineEvent(3, "boom: error occurred")]}
        version={1}
      />,
    );
    expect(screen.getByRole("button", { name: "First error · line 3" })).toBeInTheDocument();
  });

  it("hides the first-error control for a SUCCESS run", () => {
    const meta: RunLogViewerEvent = {
      type: "meta",
      data: { runId: "r1", chunkCount: 1, byteCount: 10, droppedBytes: 0, complete: true, status: "COMPLETED", firstErrorLine: 3 },
    };
    render(
      <RunLogViewer
        runId="r1"
        runTerminal logFinalized={false} runResult="SUCCESS"
        frames={[meta, lineEvent(3, "vitest: failure deletes tiles")]}
        version={1}
      />,
    );
    expect(screen.queryByRole("button", { name: /First error/ })).toBeNull();
  });

  it("hides the first-error control while the run has no result", () => {
    const meta: RunLogViewerEvent = {
      type: "meta",
      data: { runId: "r1", chunkCount: 1, byteCount: 10, droppedBytes: 0, complete: true, status: "RUNNING", firstErrorLine: 3 },
    };
    render(
      <RunLogViewer
        runId="r1"
        runTerminal={false} logFinalized={false}
        frames={[meta, lineEvent(3, "boom: error occurred")]}
        version={1}
      />,
    );
    expect(screen.queryByRole("button", { name: /First error/ })).toBeNull();
  });

  it("takes the first-error line from the end frame after a watched build fails", () => {
    const meta: RunLogViewerEvent = {
      type: "meta",
      data: { runId: "r1", chunkCount: 1, byteCount: 10, droppedBytes: 0, complete: true, status: "RUNNING", firstErrorLine: 2 },
    };
    const { rerender } = render(
      <RunLogViewer
        runId="r1"
        runTerminal={false} logFinalized={false}
        frames={[meta, lineEvent(1, "step one"), lineEvent(2, "error-reporter built")]}
        version={1}
      />,
    );
    rerender(
      <RunLogViewer
        runId="r1"
        runTerminal logFinalized={false} runResult="FAILURE"
        frames={[
          meta, lineEvent(1, "step one"), lineEvent(2, "error-reporter built"),
          lineEvent(3, "step two"), lineEvent(4, "--- FAIL: TestX (0.01s)"),
        ]}
        version={2}
      />,
    );
    expect(screen.getByRole("button", { name: "First error · line 2" })).toBeInTheDocument();

    rerender(
      <RunLogViewer
        runId="r1"
        runTerminal logFinalized={false} runResult="FAILURE"
        frames={[
          meta, lineEvent(1, "step one"), lineEvent(2, "error-reporter built"),
          lineEvent(3, "step two"), lineEvent(4, "--- FAIL: TestX (0.01s)"),
          { type: "end", data: { result: "FAILURE", logComplete: true, firstErrorLine: 4 } },
        ]}
        version={3}
      />,
    );
    expect(screen.getByRole("button", { name: "First error · line 4" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "First error · line 2" })).toBeNull();
  });

  it("shows the first-error control from the end frame when meta carried none", () => {
    const meta: RunLogViewerEvent = {
      type: "meta",
      data: { runId: "r1", chunkCount: 1, byteCount: 10, droppedBytes: 0, complete: true, status: "COMPLETED" },
    };
    render(
      <RunLogViewer
        runId="r1"
        runTerminal logFinalized={false} runResult="FAILURE"
        frames={[meta, lineEvent(1, "ERROR: boom"), { type: "end", data: { result: "FAILURE", logComplete: true, firstErrorLine: 1 } }]}
        version={1}
      />,
    );
    expect(screen.getByRole("button", { name: "First error · line 1" })).toBeInTheDocument();
  });

  it("drops the meta first-error line when the end frame names no line", () => {
    const meta: RunLogViewerEvent = {
      type: "meta",
      data: { runId: "r1", chunkCount: 1, byteCount: 10, droppedBytes: 0, complete: true, status: "COMPLETED", firstErrorLine: 3 },
    };
    render(
      <RunLogViewer
        runId="r1"
        runTerminal logFinalized={false} runResult="FAILURE"
        frames={[meta, lineEvent(3, "boom: error occurred"), { type: "end", data: { result: "FAILURE", logComplete: true } }]}
        version={1}
      />,
    );
    expect(screen.queryByRole("button", { name: /First error/ })).toBeNull();
  });

  it("shows a sticky-style header from a stage event and a gap row from a gap event", () => {
    const stage: RunLogViewerEvent = {
      type: "stage",
      data: { stageId: "1", name: "Build", status: "IN_PROGRESS", startOffset: 0, startLine: 1 },
    };
    const { rerender } = render(
      <RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={[]} version={0} />,
    );
    rerender(
      <RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={[stage, lineEvent(1, "built", "1")]} version={1} />,
    );
    expect(screen.getAllByText("Build: Running").length).toBeGreaterThan(0);

    rerender(
      <RunLogViewer
        runId="r1"
        runTerminal={false} logFinalized={false}
        frames={[stage, lineEvent(1, "built", "1"), { type: "gap", data: { seq: 4, off: 100 } }]}
        version={2}
      />,
    );
    expect(screen.getByText("Missing bytes at sequence 4.")).toBeInTheDocument();
  });

  it("shows one gap row per sequence when a reconnect sends the gap again", () => {
    const gap: RunLogViewerEvent = { type: "gap", data: { seq: 4, off: 100 } };
    const { rerender } = render(
      <RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={[gap]} version={1} />,
    );
    rerender(
      <RunLogViewer
        runId="r1"
        runTerminal={false} logFinalized={false}
        frames={[gap, { type: "gap", data: { seq: 4, off: 100 } }, { type: "gap", data: { seq: 5, off: 200 } }]}
        version={3}
      />,
    );
    expect(screen.getAllByText("Missing bytes at sequence 4.")).toHaveLength(1);
    expect(screen.getByText("Missing bytes at sequence 5.")).toBeInTheDocument();
  });

  it("states the log is still being written for a stopped, unfinalized run after meta and before end", () => {
    const { rerender } = render(
      <RunLogViewer runId="r1" runTerminal logFinalized={false} frames={[]} version={0} />,
    );
    // No meta event yet: the log state is not known, so no notice renders.
    expect(screen.queryByText("The log is still being written.")).not.toBeInTheDocument();

    rerender(<RunLogViewer runId="r1" runTerminal logFinalized={false} frames={[metaFrame]} version={1} />);
    expect(screen.getByText("The log is still being written.")).toBeInTheDocument();
  });

  it("shows no writing notice for a stopped run whose record reports the log finalized", () => {
    render(<RunLogViewer runId="r1" runTerminal logFinalized frames={[metaFrame, lineEvent(1, "done")]} version={1} />);
    expect(screen.getByText("done")).toBeInTheDocument();
    expect(screen.queryByText("The log is still being written.")).not.toBeInTheDocument();
  });

  it("scrolls the page to the viewer for a URL permalink", () => {
    const spy = vi.fn();
    const original = HTMLElement.prototype.scrollIntoView;
    HTMLElement.prototype.scrollIntoView = spy;
    const restoreRect = stubViewerBelowFold();
    try {
      window.location.hash = "#L2";
      render(
        <RunLogViewer
          runId="r1"
          runTerminal={false}
          logFinalized={false}
          frames={[lineEvent(1, "first"), lineEvent(2, "second")]}
          version={1}
        />,
      );
      expect(mockScrollToIndex).toHaveBeenCalledWith(1, { align: "center" });
      expect(spy).toHaveBeenCalledTimes(1);
      expect(spy).toHaveBeenCalledWith({ block: "start" });
      expect(spy.mock.contexts[0]).toBe(screen.getByLabelText("Console log").parentElement);
    } finally {
      restoreRect();
      HTMLElement.prototype.scrollIntoView = original;
    }
  });

  it("a toolbar jump brings the viewer into view", () => {
    const spy = vi.fn();
    const original = HTMLElement.prototype.scrollIntoView;
    HTMLElement.prototype.scrollIntoView = spy;
    const restoreRect = stubViewerBelowFold();
    try {
      window.location.hash = "#L2";
      const meta: RunLogViewerEvent = {
        type: "meta",
        data: { ...(metaFrame.data as object), firstErrorLine: 2 },
      };
      const { rerender } = render(
        <RunLogViewer runId="r1" runTerminal={false} logFinalized={false} runResult="FAILURE" frames={[meta]} version={1} />,
      );
      // The toolbar jump names the same line before its row arrives.
      fireEvent.click(screen.getByRole("button", { name: "First error · line 2" }));
      rerender(
        <RunLogViewer
          runId="r1"
          runTerminal={false}
          logFinalized={false}
          runResult="FAILURE"
          frames={[meta, lineEvent(1, "first"), lineEvent(2, "boom: error")]}
          version={2}
        />,
      );
      expect(mockScrollToIndex).toHaveBeenCalledWith(1, { align: "center" });
      expect(spy).toHaveBeenCalledWith({ block: "start" });
    } finally {
      restoreRect();
      HTMLElement.prototype.scrollIntoView = original;
    }
  });

  it("First error opens a folded group and brings the viewer into view", () => {
    const spy = vi.fn();
    const original = HTMLElement.prototype.scrollIntoView;
    HTMLElement.prototype.scrollIntoView = spy;
    const restoreRect = stubViewerBelowFold();
    try {
      render(
        <RunLogViewer
          runId="r1"
          runTerminal={false}
          logFinalized={false}
          runResult="FAILURE"
          frames={[
            { type: "meta", data: { ...(metaFrame.data as object), firstErrorLine: 3 } },
            lineEvent(1, "Agent pod-1 is provisioned from template jnlp-agent"),
            lineEvent(2, "---"),
            lineEvent(3, "boom: error"),
            lineEvent(4, ""),
          ]}
          version={1}
        />,
      );
      expect(screen.queryByText("boom: error")).toBeNull();
      fireEvent.click(screen.getByRole("button", { name: "First error · line 3" }));
      // The manifest opens on the jump: rows are L1, fold, L2, L3, L4.
      expect(mockScrollToIndex).toHaveBeenCalledWith(3, { align: "center" });
      expect(screen.getByText("boom: error")).toBeTruthy();
      expect(spy).toHaveBeenCalledWith({ block: "start" });
    } finally {
      restoreRect();
      HTMLElement.prototype.scrollIntoView = original;
    }
  });

  it("shows an incomplete-log banner naming the reason from the end event", () => {
    const { rerender } = render(
      <RunLogViewer runId="r1" runTerminal logFinalized={false} frames={[]} version={0} />,
    );
    rerender(
      <RunLogViewer
        runId="r1"
        runTerminal logFinalized={false}
        frames={[{ type: "end", data: { result: "FAILURE", logComplete: false, incompleteReason: "chunks lost" } }]}
        version={1}
      />,
    );
    expect(screen.getByRole("alert")).toHaveTextContent("chunks lost");
    expect(screen.queryByText("The log is still being written.")).not.toBeInTheDocument();
  });

  it("scrollToLine waits for the row, highlights it, and turns Follow off", () => {
    const handleRef = createRef<RunLogViewerHandle>();
    const viewer = (frames: RunLogViewerEvent[], version: number) => (
      <RunLogViewer
        ref={handleRef}
        runId="r1"
        runTerminal={false}
        logFinalized={false}
        frames={frames}
        version={version}
      />
    );
    const { rerender } = render(viewer([metaFrame, lineEvent(1, "one")], 2));
    act(() => handleRef.current?.scrollToLine(2));
    expect(mockScrollToIndex).not.toHaveBeenCalledWith(expect.anything(), { align: "center" });

    rerender(viewer([metaFrame, lineEvent(1, "one"), lineEvent(2, "boom")], 3));
    expect(mockScrollToIndex).toHaveBeenCalledWith(1, { align: "center" });
    expect(document.getElementById("L2")?.className).toContain("highlighted");
    expect(screen.getByRole("button", { name: "Follow" })).toHaveAttribute("aria-pressed", "false");
  });

  it("exposes scrollToStage on its imperative handle, for a stage selection", () => {
    const handleRef = createRef<RunLogViewerHandle>();
    const { rerender } = render(
      <RunLogViewer ref={handleRef} runId="r1" runTerminal={false} logFinalized={false} frames={[]} version={0} />,
    );
    rerender(
      <RunLogViewer
        ref={handleRef}
        runId="r1"
        runTerminal={false} logFinalized={false}
        frames={[
          { type: "stage", data: { stageId: "19", name: "Unit tests", status: "SUCCESS", startOffset: 0, startLine: 1 } },
          lineEvent(1, "ran", "19"),
        ]}
        version={1}
      />,
    );
    act(() => handleRef.current?.scrollToStage("19"));
    expect(mockScrollToIndex).toHaveBeenCalledWith(0, { align: "start" });
  });

  it("exposes focusSearch, toggleFollow, and toggleTimestamps on its imperative handle", () => {
    const handleRef = createRef<RunLogViewerHandle>();
    render(
      <RunLogViewer ref={handleRef} runId="r1" runTerminal={false} logFinalized={false} frames={[]} version={0} />,
    );
    act(() => handleRef.current?.toggleTimestamps());
    act(() => handleRef.current?.toggleFollow());
    expect(screen.getByRole("button", { name: "Follow" })).toHaveAttribute("aria-pressed", "false");
    act(() => handleRef.current?.focusSearch());
    expect(screen.getByLabelText("Search the log")).toHaveFocus();
  });

  it("places stage headers from line attribution, not from stage frame order", () => {
    render(
      <RunLogViewer
        runId="r1"
        runTerminal={false} logFinalized={false}
        frames={[
          stageFrame("4", "Fan"),
          stageFrame("8", "Branch: Alpha"),
          stageFrame("12", "Alpha"),
          stageFrame("14", "Bravo"),
          stageFrame("16", "Charlie"),
          lineEvent(1, "a1", "12"),
          lineEvent(2, "a2", "12"),
          lineEvent(3, "b1", "14"),
          lineEvent(4, "c1", "16"),
          lineEvent(5, "a3", "12"),
          lineEvent(6, "b2", "14"),
          lineEvent(7, "f1", "4"),
          lineEvent(8, "c2", "16"),
        ]}
        version={1}
      />,
    );
    const order = Array.from(document.querySelectorAll("[data-index]")).map(
      (row) => row.firstElementChild?.id || "-",
    );
    expect(order).toEqual([
      "stage-12", "L1", "L2", "stage-14", "L3", "stage-16", "L4",
      "-", "L5", "-", "L6", "stage-4", "L7", "-", "L8",
    ]);
  });

  it("scrolls to a mid-log stage on selection", () => {
    const handleRef = createRef<RunLogViewerHandle>();
    render(
      <RunLogViewer
        ref={handleRef}
        runId="r1"
        runTerminal={false} logFinalized={false}
        frames={[stageFrame("12", "Alpha"), lineEvent(1, "a1", "12"), stageFrame("14", "Bravo"), lineEvent(2, "b1", "14")]}
        version={1}
      />,
    );
    mockScrollToIndex.mockClear();
    act(() => handleRef.current?.scrollToStage("14"));
    expect(mockScrollToIndex).toHaveBeenCalledWith(2, { align: "start" });
  });

  it("turns follow off after a stage selection, and later rows do not pull the view to the end", () => {
    const handleRef = createRef<RunLogViewerHandle>();
    const base: RunLogViewerEvent[] = [stageFrame("12", "Alpha"), lineEvent(1, "a1", "12"), lineEvent(2, "a2", "12")];
    const { rerender } = render(
      <RunLogViewer ref={handleRef} runId="r1" runTerminal={false} logFinalized={false} frames={base} version={1} />,
    );
    act(() => handleRef.current?.scrollToStage("12"));
    expect(screen.getByRole("button", { name: "Follow" })).toHaveAttribute("aria-pressed", "false");

    mockScrollToIndex.mockClear();
    rerender(
      <RunLogViewer
        ref={handleRef}
        runId="r1"
        runTerminal={false} logFinalized={false}
        frames={[...base, lineEvent(3, "a3", "12"), lineEvent(4, "a4", "12")]}
        version={2}
      />,
    );
    expect(mockScrollToIndex).not.toHaveBeenCalledWith(expect.anything(), { align: "end" });
  });

  it("resolves a selection of a stage with no lines to its first descendant header", () => {
    const handleRef = createRef<RunLogViewerHandle>();
    const stages: RunStage[] = [
      { stageId: "8", name: "Branch: Alpha", status: "SUCCESS" },
      { stageId: "12", name: "Alpha", status: "SUCCESS", parentId: "8" },
    ];
    render(
      <RunLogViewer
        ref={handleRef}
        runId="r1"
        runTerminal={false} logFinalized={false}
        stages={stages}
        frames={[stageFrame("8", "Branch: Alpha"), stageFrame("12", "Alpha"), lineEvent(1, "a1", "12"), lineEvent(2, "a2", "12")]}
        version={1}
      />,
    );
    mockScrollToIndex.mockClear();
    act(() => handleRef.current?.scrollToStage("8"));
    expect(mockScrollToIndex).toHaveBeenCalledWith(0, { align: "start" });
  });

  it("holds a stage selection until the stage's first line arrives (live)", () => {
    const handleRef = createRef<RunLogViewerHandle>();
    const first = [stageFrame("12", "Alpha"), lineEvent(1, "a1", "12")];
    const { rerender } = render(
      <RunLogViewer ref={handleRef} runId="r1" runTerminal={false} logFinalized={false} frames={first} version={1} />,
    );
    mockScrollToIndex.mockClear();
    act(() => handleRef.current?.scrollToStage("14"));
    expect(mockScrollToIndex).not.toHaveBeenCalledWith(expect.anything(), { align: "start" });

    rerender(
      <RunLogViewer
        ref={handleRef}
        runId="r1"
        runTerminal={false} logFinalized={false}
        frames={[...first, stageFrame("14", "Bravo"), lineEvent(2, "b1", "14")]}
        version={2}
      />,
    );
    expect(mockScrollToIndex).toHaveBeenCalledWith(2, { align: "start" });
  });

  it("resolves a cold #stage-<id> fragment once rows arrive and scrolls the page", () => {
    window.location.hash = "#stage-14";
    const original = HTMLElement.prototype.scrollIntoView;
    const scrollIntoView = vi.fn();
    HTMLElement.prototype.scrollIntoView = scrollIntoView;
    const restoreRect = stubViewerBelowFold();
    try {
      const { rerender } = render(
        <RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={[]} version={0} />,
      );
      expect(mockScrollToIndex).not.toHaveBeenCalledWith(expect.anything(), { align: "start" });

      rerender(
        <RunLogViewer
          runId="r1"
          runTerminal={false} logFinalized={false}
          frames={[stageFrame("12", "Alpha"), lineEvent(1, "a1", "12"), stageFrame("14", "Bravo"), lineEvent(2, "b1", "14")]}
          version={1}
        />,
      );
      expect(mockScrollToIndex).toHaveBeenCalledWith(2, { align: "start" });
      expect(scrollIntoView).toHaveBeenCalledWith({ block: "start" });
    } finally {
      restoreRect();
      HTMLElement.prototype.scrollIntoView = original;
    }
  });

  it("a #L permalink still resolves with stage headers present", () => {
    window.location.hash = "#L2";
    render(
      <RunLogViewer
        runId="r1"
        runTerminal={false} logFinalized={false}
        frames={[stageFrame("12", "Alpha"), lineEvent(1, "a1", "12"), lineEvent(2, "a2", "12")]}
        version={1}
      />,
    );
    expect(mockScrollToIndex).toHaveBeenCalledWith(2, { align: "center" });
  });

  it("renders the log when a #stage- fragment holds a malformed percent escape", () => {
    window.location.hash = "#stage-%";
    render(
      <RunLogViewer
        runId="r1"
        runTerminal={false} logFinalized={false}
        frames={[lineEvent(1, "still here")]}
        version={1}
      />,
    );
    expect(screen.getByText("still here")).toBeInTheDocument();
  });

  it("turns follow off and disables it for a finished log", () => {
    render(
      <RunLogViewer
        runId="r1"
        runTerminal logFinalized
        frames={[lineEvent(1, "one")]}
        version={1}
      />,
    );
    const follow = screen.getByRole("button", { name: "Follow" });
    expect(follow).toBeDisabled();
    expect(follow).toHaveAttribute("aria-pressed", "false");
  });

  it("keeps follow on for a stopped run whose log is still being written", () => {
    render(
      <RunLogViewer
        runId="r1"
        runTerminal logFinalized={false}
        frames={[lineEvent(1, "one")]}
        version={1}
      />,
    );
    const follow = screen.getByRole("button", { name: "Follow" });
    expect(follow).toBeEnabled();
    expect(follow).toHaveAttribute("aria-pressed", "true");
  });

  it("disables follow when the end frame arrives", () => {
    const { rerender } = render(
      <RunLogViewer
        runId="r1"
        runTerminal logFinalized={false}
        frames={[lineEvent(1, "one")]}
        version={1}
      />,
    );
    expect(screen.getByRole("button", { name: "Follow" })).toHaveAttribute("aria-pressed", "true");
    rerender(
      <RunLogViewer
        runId="r1"
        runTerminal logFinalized={false}
        frames={[
          lineEvent(1, "one"),
          { type: "end", data: { result: "SUCCESS", logComplete: true } },
        ]}
        version={2}
      />,
    );
    const follow = screen.getByRole("button", { name: "Follow" });
    expect(follow).toBeDisabled();
    expect(follow).toHaveAttribute("aria-pressed", "false");
  });

  it("collapses and expands a stage from its header button", () => {
    render(
      <RunLogViewer
        runId="r1"
        runTerminal={false}
        logFinalized={false}
        frames={[stageFrame("12", "Alpha"), lineEvent(1, "a1", "12"), lineEvent(2, "a2", "12"), stageFrame("14", "Bravo"), lineEvent(3, "b1", "14")]}
        version={1}
      />,
    );
    const header = screen.getByRole("button", { name: /Alpha: Passed/ });
    expect(header.getAttribute("aria-expanded")).toBe("true");
    expect(document.getElementById("L1")).not.toBeNull();

    fireEvent.click(header);
    expect(header.getAttribute("aria-expanded")).toBe("false");
    expect(document.getElementById("L1")).toBeNull();
    expect(document.getElementById("L2")).toBeNull();
    expect(document.getElementById("L3")).not.toBeNull();

    fireEvent.click(header);
    expect(header.getAttribute("aria-expanded")).toBe("true");
    expect(document.getElementById("L1")).not.toBeNull();
  });

  it("folds the pod manifest and expands it on click", () => {
    render(
      <RunLogViewer
        runId="r1"
        runTerminal={false}
        logFinalized={false}
        frames={[
          lineEvent(1, "Agent pod-1 is provisioned from template jnlp-agent"),
          lineEvent(2, "---"),
          lineEvent(3, "kind: Pod"),
          lineEvent(4, ""),
          lineEvent(5, "after"),
        ]}
        version={1}
      />,
    );
    const fold = screen.getByRole("button", { name: "Agent pod manifest · 3 lines" });
    expect(fold.getAttribute("aria-expanded")).toBe("false");
    expect(document.getElementById("L3")).toBeNull();
    expect(document.getElementById("L5")).not.toBeNull();

    fireEvent.click(fold);
    expect(fold.getAttribute("aria-expanded")).toBe("true");
    expect(document.getElementById("L3")).not.toBeNull();
  });

  it("search finds a line in a folded manifest and expands it", () => {
    render(
      <RunLogViewer
        runId="r1"
        runTerminal={false}
        logFinalized={false}
        frames={[
          lineEvent(1, "Agent pod-1 is provisioned from template jnlp-agent"),
          lineEvent(2, "---"),
          lineEvent(3, "kind: Pod"),
          lineEvent(4, ""),
        ]}
        version={1}
      />,
    );
    expect(document.getElementById("L3")).toBeNull();
    const input = screen.getByLabelText("Search the log");
    fireEvent.change(input, { target: { value: "kind: Pod" } });
    fireEvent.keyDown(input, { key: "Enter" });
    expect(document.getElementById("L3")).not.toBeNull();
  });

  it("a stage selection expands a collapsed stage", () => {
    const ref = createRef<RunLogViewerHandle>();
    render(
      <RunLogViewer
        ref={ref}
        runId="r1"
        runTerminal={false}
        logFinalized={false}
        frames={[stageFrame("12", "Alpha"), lineEvent(1, "a1", "12"), stageFrame("14", "Bravo"), lineEvent(2, "b1", "14")]}
        version={1}
      />,
    );
    const header = screen.getByRole("button", { name: /Alpha: Passed/ });
    fireEvent.click(header);
    expect(document.getElementById("L1")).toBeNull();

    act(() => ref.current?.scrollToStage("12"));
    expect(header.getAttribute("aria-expanded")).toBe("true");
    expect(document.getElementById("L1")).not.toBeNull();
  });
});

describe("RunLogViewer — Follow and the scroll events of the viewer itself", () => {
  const frames = [lineEvent(1, "one"), lineEvent(2, "two")];
  const follow = () => screen.getByRole("button", { name: "Follow" }).getAttribute("aria-pressed");

  /** Gives the scroll box a height, because JSDOM has no layout. */
  function box(contentHeight: number): HTMLElement {
    const el = screen.getByLabelText("Console log");
    Object.defineProperty(el, "clientHeight", { configurable: true, value: 700 });
    Object.defineProperty(el, "scrollHeight", { configurable: true, value: contentHeight });
    return el;
  }

  it("keeps Follow on when the content shrinks and the browser moves the view to the new end", () => {
    render(<RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={frames} version={1} />);
    let el = box(1525);
    act(() => writeScroll(825));
    fireEvent.scroll(el);
    // The rows measure smaller than their estimate, so the end moves up.
    el = box(1513);
    fireEvent.scroll(el, { target: { scrollTop: 813 } });
    expect(follow()).toBe("true");
  });

  it("keeps Follow on for a scroll up that the virtualizer writes", () => {
    render(<RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={frames} version={1} />);
    const el = box(2000);
    act(() => writeScroll(900));
    fireEvent.scroll(el);
    act(() => writeScroll(850));
    fireEvent.scroll(el);
    expect(follow()).toBe("true");
  });

  it("turns Follow off when the reader scrolls up from the end", () => {
    render(<RunLogViewer runId="r1" runTerminal={false} logFinalized={false} frames={frames} version={1} />);
    const el = box(1525);
    act(() => writeScroll(825));
    fireEvent.scroll(el);
    fireEvent.scroll(el, { target: { scrollTop: 800 } });
    expect(follow()).toBe("false");
  });
});

describe("RunLogViewer — the stage in view", () => {
  // rows: 0 H12, 1 L1, 2 L2, 3 H14, 4 L3, 5 H16, 6 L4
  const log = [
    stageFrame("12", "Alpha"),
    stageFrame("14", "Bravo"),
    stageFrame("16", "Charlie"),
    lineEvent(1, "one", "12"),
    lineEvent(2, "two", "12"),
    lineEvent(3, "three", "14"),
    lineEvent(4, "four", "16"),
  ];

  function setup(props: Partial<React.ComponentProps<typeof RunLogViewer>> = {}) {
    const onStageInView = vi.fn();
    const handle = createRef<RunLogViewerHandle>();
    const element = (over: Partial<React.ComponentProps<typeof RunLogViewer>> = {}) => (
      <RunLogViewer
        ref={handle}
        runId="r1"
        runTerminal
        logFinalized
        frames={log}
        version={1}
        onStageInView={onStageInView}
        {...props}
        {...over}
      />
    );
    const view = render(element());
    /** Scrolls as the reader does: the view moves to a row with no write of the viewer. */
    const readerScroll = (row: number) => {
      firstRow = row;
      fireEvent.scroll(screen.getByLabelText("Console log"), { target: { scrollTop: row * 22 + 5 } });
      view.rerender(element());
    };
    return { onStageInView, handle, readerScroll, rerender: (o: Parameters<typeof element>[0]) => view.rerender(element(o)) };
  }

  it("reports the stage of the first row on load and after each scroll of the reader", () => {
    const { onStageInView, readerScroll } = setup();
    expect(onStageInView).toHaveBeenLastCalledWith("12");
    readerScroll(4);
    expect(onStageInView).toHaveBeenLastCalledWith("14");
    readerScroll(1);
    expect(onStageInView).toHaveBeenLastCalledWith("12");
  });

  it("reports a selected stage that cannot reach the top, until the reader scrolls", () => {
    const { onStageInView, handle, readerScroll } = setup();
    act(() => handle.current?.scrollToStage("16"));
    expect(onStageInView).toHaveBeenLastCalledWith("16");

    // The jump's own scroll keeps the mark, also with another stage at the top.
    onStageInView.mockClear();
    firstRow = 3;
    act(() => writeScroll(66));
    fireEvent.scroll(screen.getByLabelText("Console log"));
    expect(onStageInView).not.toHaveBeenCalled();

    readerScroll(4);
    expect(onStageInView.mock.calls).toEqual([["14"]]);
  });

  it("reports the stage of the line of a jump, not of the first row", () => {
    const { onStageInView, handle } = setup();
    act(() => handle.current?.scrollToLine(3));
    expect(onStageInView).toHaveBeenLastCalledWith("14");
  });

  it("reports the stage of a cold line address", () => {
    window.location.hash = "#L4";
    const { onStageInView } = setup();
    expect(onStageInView).toHaveBeenLastCalledWith("16");
  });

  it("reports the stage of the first-error jump", () => {
    const { onStageInView } = setup({
      runResult: "FAILURE",
      frames: [
        { type: "meta", data: { runId: "r1", chunkCount: 1, byteCount: 1, droppedBytes: 0, complete: true, status: "", firstErrorLine: 3 } },
        ...log,
      ],
    });
    fireEvent.click(screen.getByRole("button", { name: /First error/ }));
    expect(onStageInView).toHaveBeenLastCalledWith("14");
  });

  it("reports the running stage while Follow is on, and again when Follow turns on after a jump", () => {
    const running: RunLogViewerEvent[] = [
      ...log,
      { type: "stage", data: { stageId: "16", name: "Charlie", status: "IN_PROGRESS", startOffset: 0, startLine: 0 } },
    ];
    const { onStageInView, handle } = setup({ runTerminal: false, logFinalized: false, frames: running });
    expect(onStageInView).toHaveBeenLastCalledWith("16");
    act(() => handle.current?.scrollToStage("12"));
    expect(onStageInView).toHaveBeenLastCalledWith("12");
    fireEvent.click(screen.getByRole("button", { name: "Follow" }));
    expect(onStageInView).toHaveBeenLastCalledWith("16");
  });

  it("drops a pending selection when the reader scrolls, so a later header does not move the view", () => {
    const { handle, readerScroll, rerender } = setup({ runTerminal: false, logFinalized: false });
    act(() => handle.current?.scrollToStage("18"));
    readerScroll(1);
    mockScrollToIndex.mockClear();
    rerender({ frames: [...log, stageFrame("18", "Delta"), lineEvent(5, "five", "18")], version: 2 });
    expect(screen.getByText("five")).toBeInTheDocument();
    expect(mockScrollToIndex).not.toHaveBeenCalledWith(expect.anything(), { align: "start" });
  });

  it("does not report the same stage twice", () => {
    const { onStageInView, readerScroll } = setup();
    readerScroll(1);
    readerScroll(2);
    // The first report comes before the first line and clears an older value.
    expect(onStageInView.mock.calls).toEqual([[null], ["12"]]);
  });
});

describe("RunLogViewer — the page scroll of a stage jump", () => {
  const stages: RunStage[] = [{ stageId: "14", name: "Test", status: "SUCCESS" }];
  const original = HTMLElement.prototype.scrollIntoView;
  let restoreRect = () => {};
  const scrollIntoView = vi.fn();
  beforeEach(() => {
    scrollIntoView.mockClear();
    HTMLElement.prototype.scrollIntoView = scrollIntoView;
    restoreRect = stubViewerBelowFold();
  });
  afterEach(() => {
    HTMLElement.prototype.scrollIntoView = original;
    restoreRect();
  });
  const viewer = (props: Partial<RunLogViewerProps> & { ref?: Ref<RunLogViewerHandle> } = {}) => (
    <RunLogViewer
      runId="r1"
      runTerminal={false}
      logFinalized={false}
      stages={stages}
      frames={[lineEvent(1, "before"), stageFrame("14", "Test"), lineEvent(2, "one", "14")]}
      version={1}
      {...props}
    />
  );

  it("scrolls the log and never the page for a selection", () => {
    const ref = createRef<RunLogViewerHandle>();
    render(viewer({ ref }));
    act(() => ref.current!.scrollToStage("14"));
    expect(mockScrollToIndex).toHaveBeenLastCalledWith(1, { align: "start" });
    expect(scrollIntoView).not.toHaveBeenCalled();
  });

  it("takes the jump of the mount from the page, before a line that the address names", () => {
    window.location.hash = "#L1";
    render(viewer({ openingJump: { stageId: "14", page: false } }));
    expect(mockScrollToIndex).toHaveBeenLastCalledWith(1, { align: "start" });
    expect(document.getElementById("L1")!.className).not.toMatch(/highlighted/);
    expect(scrollIntoView).not.toHaveBeenCalled();
  });

  it("starts no jump for null, also with a stage in the address", () => {
    window.location.hash = "#stage-14";
    render(viewer({ openingJump: null }));
    expect(mockScrollToIndex).not.toHaveBeenCalledWith(1, { align: "start" });
  });

  it("reports the end of the address jump when it resolves, and when the reader drops it", () => {
    const onAddressDone = vi.fn();
    const props = { openingJump: { stageId: "14", page: true }, onAddressDone };
    const first = render(viewer(props));
    expect(scrollIntoView).toHaveBeenCalledTimes(1);
    expect(onAddressDone).toHaveBeenCalledTimes(1);
    first.unmount();
    expect(onAddressDone).toHaveBeenCalledTimes(1);

    onAddressDone.mockClear();
    render(viewer({ ...props, frames: [] }));
    expect(onAddressDone).not.toHaveBeenCalled();
    fireEvent.scroll(screen.getByLabelText("Console log"), { target: { scrollTop: 200 } });
    expect(onAddressDone).toHaveBeenCalledTimes(1);
  });
});

describe("log and mark", () => {
  it("A scroll of the log moves the mark", () => {
    const stages: RunStage[] = [
      { stageId: "12", name: "Build", status: "SUCCESS", startedAt: "2026-01-01T00:00:00Z" },
      { stageId: "14", name: "Test", status: "SUCCESS", startedAt: "2026-01-01T00:00:01Z" },
    ];
    const frames = [
      stageFrame("12", "Build"),
      stageFrame("14", "Test"),
      lineEvent(1, "one", "12"),
      lineEvent(2, "two", "14"),
    ];
    const ref = createRef<RunLogViewerHandle>();
    function Page() {
      const [current, setCurrent] = useState<string | null>(null);
      return (
        <StageFrame stages={stages} frames={frames} version={1} terminal current={current}>
          <PipelineCard onSelect={() => {}} skipTo="after" />
          <RunLogViewer ref={ref} runId="r1" runTerminal logFinalized stages={stages} frames={frames} version={1} onStageInView={setCurrent} />
        </StageFrame>
      );
    }
    render(<Page />);
    const marked = () =>
      Array.from(document.querySelectorAll('nav[aria-label="Stages"] [aria-current]')).map((n) => n.getAttribute("href"));
    // A selected stage keeps the mark until the reader scrolls the log.
    act(() => ref.current!.scrollToStage("12"));
    firstRow = 3;
    act(() => ref.current!.toggleTimestamps());
    expect(marked()).toEqual(["#stage-12"]);
    fireEvent.scroll(screen.getByLabelText("Console log"), { target: { scrollTop: 60 } });
    expect(marked()).toEqual(["#stage-14"]);
  });
});
