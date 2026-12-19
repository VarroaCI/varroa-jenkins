import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { renderHook, waitFor, act } from "@testing-library/react";
import { MAX_MINT_REFUSALS, useEventStream, type SSEEvent } from "./useEventStream";
import { ApiError, bffFetch } from "./useApi";

vi.mock("./useApi", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./useApi")>()),
  bffFetch: vi.fn(),
}));
const mockBffFetch = vi.mocked(bffFetch);

// ---- Mock EventSource aligned with the hook's property-handler usage ----
class MockEventSource {
  static instances: MockEventSource[] = [];
  onopen: (() => void) | null = null;
  onmessage: ((e: MessageEvent) => void) | null = null;
  onerror: ((e: Event) => void) | null = null;
  listeners = new Map<string, (e: MessageEvent) => void>();
  url: string;
  wasClosed = false;

  constructor(url: string) {
    this.url = url;
    MockEventSource.instances.push(this);
  }
  close() {
    this.wasClosed = true;
  }
  addEventListener(type: string, listener: (e: MessageEvent) => void) {
    this.listeners.set(type, listener);
  }
  emitOpen() {
    this.onopen?.();
  }
  emitMessage(data: string) {
    this.onmessage?.(new MessageEvent("message", { data }));
  }
  emitNamedEvent(type: string, data: string) {
    this.listeners.get(type)?.(new MessageEvent(type, { data }));
  }
  emitError() {
    this.onerror?.(new Event("error"));
  }
}

beforeEach(() => {
  MockEventSource.instances = [];
  vi.stubGlobal("EventSource", MockEventSource as unknown as typeof EventSource);
  mockBffFetch.mockReset();
  mockBffFetch.mockResolvedValue({ ticket: "vst_abc", expiresInSeconds: 30 });
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("useEventStream", () => {
  it("does not connect when baseUrl or scope is null", () => {
    renderHook(() => useEventStream("/x", null));
    renderHook(() => useEventStream(null, "brood"));
    expect(mockBffFetch).not.toHaveBeenCalled();
    expect(MockEventSource.instances).toHaveLength(0);
  });

  it("mints a scoped ticket then connects with ?ticket=", async () => {
    renderHook(() => useEventStream("/api/v1/stream/brood", "brood"));
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));

    expect(mockBffFetch).toHaveBeenCalledWith(
      "/stream/ticket",
      expect.objectContaining({ method: "POST" }),
    );
    const body = JSON.parse((mockBffFetch.mock.calls[0][1] as RequestInit).body as string);
    expect(body.scope).toBe("brood");
    expect(MockEventSource.instances[0].url).toContain("ticket=vst_abc");
    // A session token must never appear in the stream URL.
    expect(MockEventSource.instances[0].url).not.toContain("token=");
  });

  it("appends &ticket= when the base URL already has a query", async () => {
    renderHook(() => useEventStream("/u?follow=true", "brood"));
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));
    expect(MockEventSource.instances[0].url).toContain("follow=true&ticket=");
  });

  it("parses messages into lastEvent", async () => {
    const { result } = renderHook(() => useEventStream<{ x: number }>("/u", "brood"));
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));
    const es = MockEventSource.instances[0];
    act(() => {
      es.emitOpen();
      es.emitMessage(JSON.stringify({ type: "activity", data: { x: 1 } }));
    });
    await waitFor(() => expect(result.current.lastEvent?.type).toBe("activity"));
    expect(result.current.lastEvent?.data).toEqual({ x: 1 });
  });

  it("parses named events into {type, data} via addEventListener", async () => {
    const { result } = renderHook(() =>
      useEventStream<{ x: number }>("/u", "activity", ["activity"]),
    );
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));
    const es = MockEventSource.instances[0];
    act(() => {
      es.emitOpen();
      es.emitNamedEvent("activity", JSON.stringify({ x: 42 }));
    });
    await waitFor(() => expect(result.current.lastEvent?.type).toBe("activity"));
    expect(result.current.lastEvent?.data).toEqual({ x: 42 });
  });

  it("still handles unnamed message frames when eventNames are also passed", async () => {
    const { result } = renderHook(() =>
      useEventStream<{ line: string }>("/u", "logs", ["status", "closed"]),
    );
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));
    const es = MockEventSource.instances[0];
    act(() => {
      es.emitOpen();
      // A named frame routes through addEventListener...
      es.emitNamedEvent("status", JSON.stringify({ line: "a" }));
      // ...and an unnamed frame still routes through onmessage (the logs
      // stream's bare `data:` frames are parsed straight into lastEvent).
      es.emitMessage(JSON.stringify({ type: "log", data: { line: "b" } }));
    });
    await waitFor(() => expect(result.current.lastEvent?.data).toEqual({ line: "b" }));
  });

  it("does not re-create the stream when an equal eventNames array is passed on rerender", async () => {
    const { rerender } = renderHook(
      ({ names }: { names: string[] }) => useEventStream<{ x: number }>("/u", "activity", names),
      { initialProps: { names: ["activity"] } },
    );
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));

    // useActivityFeed passes a fresh ["activity"] literal on every render; the
    // hook must normalize it to a stable key rather than tear down and re-mint
    // the stream (which would reconnect on every ingested event).
    rerender({ names: ["activity"] });
    await new Promise((r) => setTimeout(r, 50));
    expect(MockEventSource.instances).toHaveLength(1);
  });

  it("closes the stream on unmount", async () => {
    const { unmount } = renderHook(() => useEventStream("/u", "brood"));
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));
    const es = MockEventSource.instances[0];
    unmount();
    expect(es.wasClosed).toBe(true);
  });

  it("surfaces a failed ticket mint (e.g. a 403) as `error` instead of connecting silently", async () => {
    mockBffFetch.mockReset();
    mockBffFetch.mockRejectedValue(new Error("403 Forbidden"));

    const { result } = renderHook(() => useEventStream("/u", "brood"));

    await waitFor(() => expect(result.current.error?.message).toBe("403 Forbidden"));
    expect(MockEventSource.instances).toHaveLength(0);
    expect(result.current.readyState).not.toBe("open");
  });

  it("stops after MAX_MINT_REFUSALS refused mints in a row", async () => {
    for (const status of [403, 404]) {
      mockBffFetch.mockReset();
      mockBffFetch.mockRejectedValue(new ApiError(status, "refused"));
      vi.useFakeTimers({ shouldAdvanceTime: true });
      try {
        const { result, unmount } = renderHook(() => useEventStream("/u", "controller:core/ns-a/ctrl1"));
        await waitFor(() => expect(result.current.error).toBeInstanceOf(ApiError));
        await act(async () => {
          await vi.advanceTimersByTimeAsync(300_000);
        });
        expect(mockBffFetch).toHaveBeenCalledTimes(MAX_MINT_REFUSALS);
        expect(MockEventSource.instances).toHaveLength(0);
        expect(result.current.readyState).toBe("closed");
        expect(result.current.error).toBeInstanceOf(ApiError);
        unmount();
      } finally {
        vi.useRealTimers();
      }
    }
  });

  it("gets the stream back when the refusals end before the limit", async () => {
    mockBffFetch.mockReset();
    for (let i = 0; i < MAX_MINT_REFUSALS - 1; i++) {
      mockBffFetch.mockRejectedValueOnce(new ApiError(403, "refused"));
    }
    mockBffFetch.mockResolvedValue({ ticket: "vst_abc", expiresInSeconds: 30 });
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      renderHook(() => useEventStream("/u", "controller:core/ns-a/ctrl1"));
      await act(async () => {
        await vi.advanceTimersByTimeAsync(300_000);
      });
      expect(mockBffFetch).toHaveBeenCalledTimes(MAX_MINT_REFUSALS);
      expect(MockEventSource.instances).toHaveLength(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it("counts refusals in a row, so a 503 between refusals starts the count again", async () => {
    mockBffFetch.mockReset();
    for (let i = 0; i < MAX_MINT_REFUSALS - 1; i++) {
      mockBffFetch.mockRejectedValueOnce(new ApiError(403, "refused"));
    }
    mockBffFetch.mockRejectedValueOnce(new ApiError(503, "unavailable"));
    for (let i = 0; i < MAX_MINT_REFUSALS - 1; i++) {
      mockBffFetch.mockRejectedValueOnce(new ApiError(403, "refused"));
    }
    mockBffFetch.mockResolvedValue({ ticket: "vst_abc", expiresInSeconds: 30 });
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const { result } = renderHook(() => useEventStream("/u", "controller:core/ns-a/ctrl1"));
      await act(async () => {
        await vi.advanceTimersByTimeAsync(600_000);
      });
      expect(MockEventSource.instances).toHaveLength(1);
      expect(result.current.readyState).not.toBe("closed");
    } finally {
      vi.useRealTimers();
    }
  });

  it("keeps minting past the refusal limit while the mint answers 503", async () => {
    mockBffFetch.mockReset();
    for (let i = 0; i < MAX_MINT_REFUSALS + 2; i++) {
      mockBffFetch.mockRejectedValueOnce(new ApiError(503, "unavailable"));
    }
    mockBffFetch.mockResolvedValue({ ticket: "vst_abc", expiresInSeconds: 30 });
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      renderHook(() => useEventStream("/u", "brood"));
      await act(async () => {
        await vi.advanceTimersByTimeAsync(600_000);
      });
      expect(mockBffFetch).toHaveBeenCalledTimes(MAX_MINT_REFUSALS + 3);
      expect(MockEventSource.instances).toHaveLength(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it("starts the refusal count again after a minted ticket", async () => {
    mockBffFetch.mockReset();
    const refuseAFewTimes = () => {
      for (let i = 0; i < MAX_MINT_REFUSALS - 1; i++) {
        mockBffFetch.mockRejectedValueOnce(new ApiError(404, "refused"));
      }
    };
    refuseAFewTimes();
    mockBffFetch.mockResolvedValueOnce({ ticket: "vst_abc", expiresInSeconds: 30 });
    refuseAFewTimes();
    mockBffFetch.mockResolvedValue({ ticket: "vst_def", expiresInSeconds: 30 });
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      renderHook(() => useEventStream("/u", "pipelines:alpha"));
      await act(async () => {
        await vi.advanceTimersByTimeAsync(300_000);
      });
      expect(MockEventSource.instances).toHaveLength(1);
      act(() => {
        MockEventSource.instances[0].emitError();
      });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(300_000);
      });
      expect(MockEventSource.instances).toHaveLength(2);
      expect(MockEventSource.instances[1].url).toContain("ticket=vst_def");
    } finally {
      vi.useRealTimers();
    }
  });

  it("stops after the server closes the stream and the new mints are refused", async () => {
    const { result } = renderHook(() => useEventStream("/u", "controller:core/ns-a/ctrl1"));
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));
    act(() => {
      MockEventSource.instances[0].emitOpen();
    });

    mockBffFetch.mockRejectedValue(new ApiError(403, "refused"));
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      act(() => {
        MockEventSource.instances[0].emitError();
      });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(300_000);
      });
      expect(mockBffFetch).toHaveBeenCalledTimes(1 + MAX_MINT_REFUSALS);
      expect(MockEventSource.instances).toHaveLength(1);
      expect(result.current.readyState).toBe("closed");
      expect(result.current.error).toBeInstanceOf(ApiError);
    } finally {
      vi.useRealTimers();
    }
  });

  it("ignores a refused mint of a scope that changed while the mint was pending", async () => {
    let refuseFirstMint: (err: unknown) => void = () => {};
    mockBffFetch.mockImplementationOnce(
      () => new Promise((_, reject) => { refuseFirstMint = reject; }),
    );
    const { result, rerender } = renderHook(
      ({ scope }: { scope: string }) => useEventStream("/u", scope),
      { initialProps: { scope: "controller:core/ns-a/ctrl1" } },
    );
    rerender({ scope: "controller:core/ns-a/ctrl2" });
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));
    act(() => {
      MockEventSource.instances[0].emitOpen();
    });
    expect(result.current.readyState).toBe("open");

    await act(async () => {
      refuseFirstMint(new ApiError(403, "refused"));
    });
    expect(result.current.readyState).toBe("open");
    expect(result.current.error).toBeNull();
    expect(MockEventSource.instances).toHaveLength(1);
  });

  it("sets `error` on an EventSource-level failure and clears it once the connection opens", async () => {
    const { result } = renderHook(() => useEventStream("/u", "brood"));
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));
    const es = MockEventSource.instances[0];

    act(() => {
      es.emitError();
    });
    await waitFor(() => expect(result.current.error).not.toBeNull());
    expect(result.current.readyState).toBe("closed");

    act(() => {
      es.emitOpen();
    });
    await waitFor(() => expect(result.current.error).toBeNull());
    expect(result.current.readyState).toBe("open");
  });

  it("reconnects to the URL from options.resumeUrl() after an error, never on the first connect", async () => {
    const resumeUrl = vi.fn(() => "/resume?from=999");
    renderHook(() => useEventStream("/u", "brood", [], { resumeUrl }));
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));
    expect(resumeUrl).not.toHaveBeenCalled();
    expect(MockEventSource.instances[0].url).toContain("/u?ticket=");

    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      act(() => {
        MockEventSource.instances[0].emitError();
      });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(1000);
      });

      expect(MockEventSource.instances).toHaveLength(2);
      expect(resumeUrl).toHaveBeenCalledTimes(1);
      expect(MockEventSource.instances[1].url).toContain("/resume?from=999&ticket=");
    } finally {
      vi.useRealTimers();
    }
  });

  it("falls back to baseUrl on reconnect when resumeUrl() returns null", async () => {
    const resumeUrl = vi.fn(() => null);
    renderHook(() => useEventStream("/u", "brood", [], { resumeUrl }));
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));

    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      act(() => {
        MockEventSource.instances[0].emitError();
      });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(1000);
      });

      expect(MockEventSource.instances).toHaveLength(2);
      expect(resumeUrl).toHaveBeenCalledTimes(1);
      expect(MockEventSource.instances[1].url).toContain("/u?ticket=");
    } finally {
      vi.useRealTimers();
    }
  });

  it("passes every frame of one burst to onEvent, in order, and keeps the last one as lastEvent", async () => {
    const onEvent = vi.fn();
    const { result } = renderHook(() =>
      useEventStream<{ x: number }>("/u", "activity", ["activity"], { onEvent }),
    );
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));
    const es = MockEventSource.instances[0];

    act(() => {
      es.emitOpen();
      es.emitNamedEvent("activity", JSON.stringify({ x: 1 }));
      es.emitNamedEvent("activity", JSON.stringify({ x: 2 }));
      es.emitNamedEvent("activity", JSON.stringify({ x: 3 }));
    });

    // One render covers the whole burst, so lastEvent keeps only the last
    // frame of it. onEvent is the only path that sees all three.
    expect(onEvent).toHaveBeenCalledTimes(3);
    const seen = (onEvent.mock.calls as [SSEEvent<{ x: number }>][]).map(([ev]) => ev.data.x);
    expect(seen).toEqual([1, 2, 3]);
    expect(result.current.lastEvent?.data).toEqual({ x: 3 });
  });

  it("keeps the frame in lastEvent when onEvent throws", async () => {
    const onEvent = vi.fn(() => {
      throw new Error("subscriber failed");
    });
    const { result } = renderHook(() =>
      useEventStream<{ x: number }>("/u", "activity", ["activity"], { onEvent }),
    );
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));
    const es = MockEventSource.instances[0];

    // The hook sets lastEvent before it calls onEvent, so a throw from a
    // caller cannot drop the frame from lastEvent.
    let thrown: unknown = null;
    act(() => {
      try {
        es.emitNamedEvent("activity", JSON.stringify({ x: 7 }));
      } catch (err) {
        thrown = err;
      }
    });

    expect(thrown).toBeInstanceOf(Error);
    expect(onEvent).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(result.current.lastEvent?.data).toEqual({ x: 7 }));
  });

  it("passes an unnamed onmessage frame to onEvent too", async () => {
    const onEvent = vi.fn();
    const { result } = renderHook(() =>
      useEventStream<{ line: string }>("/u", "logs", ["status"], { onEvent }),
    );
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));
    const es = MockEventSource.instances[0];

    act(() => {
      es.emitMessage(JSON.stringify({ type: "log", data: { line: "b" } }));
    });

    expect(onEvent).toHaveBeenCalledTimes(1);
    expect((onEvent.mock.calls[0][0] as SSEEvent<{ line: string }>).type).toBe("log");
    await waitFor(() => expect(result.current.lastEvent?.data).toEqual({ line: "b" }));
  });

  it("drops a malformed frame without calling onEvent", async () => {
    const onEvent = vi.fn();
    renderHook(() => useEventStream<{ x: number }>("/u", "activity", ["activity"], { onEvent }));
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));
    const es = MockEventSource.instances[0];

    act(() => {
      es.emitNamedEvent("activity", "{not json");
      es.emitMessage("{not json");
    });

    expect(onEvent).not.toHaveBeenCalled();
  });

  it("reads the latest onEvent closure without restarting the stream", async () => {
    const first = vi.fn();
    const second = vi.fn();
    const { rerender } = renderHook(
      ({ onEvent }: { onEvent: (ev: SSEEvent<{ x: number }>) => void }) =>
        useEventStream<{ x: number }>("/u", "activity", ["activity"], { onEvent }),
      { initialProps: { onEvent: first } },
    );
    await waitFor(() => expect(MockEventSource.instances).toHaveLength(1));

    // Call sites pass a fresh closure on every render, so the hook reads the
    // frame through a ref instead of restarting the stream.
    rerender({ onEvent: second });
    const es = MockEventSource.instances[0];
    act(() => {
      es.emitNamedEvent("activity", JSON.stringify({ x: 5 }));
    });

    expect(first).not.toHaveBeenCalled();
    expect(second).toHaveBeenCalledTimes(1);
    expect(MockEventSource.instances).toHaveLength(1);
  });
});
