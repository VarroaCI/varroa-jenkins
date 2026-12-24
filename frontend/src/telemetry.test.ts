import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { context, propagation, trace } from "@opentelemetry/api";

interface ExporterConfig {
  url: string;
  headers: () => Promise<Record<string, string>>;
}

const { exporters } = vi.hoisted(() => ({ exporters: [] as unknown[] }));
vi.mock("@opentelemetry/exporter-trace-otlp-http", () => ({
  OTLPTraceExporter: class {
    constructor(config: unknown) { exporters.push(config); }
    export() {}
    shutdown() { return Promise.resolve(); }
  },
}));

async function start(samplerRatio: number) {
  window.__VARROA_TELEMETRY__ = { tracesEnabled: true, samplerRatio };
  const { initTelemetry } = await import("./telemetry");
  initTelemetry();
  return initTelemetry;
}

describe("initTelemetry", () => {
  beforeEach(() => {
    vi.resetModules();
    exporters.length = 0;
  });

  afterEach(() => {
    trace.disable();
    context.disable();
    propagation.disable();
    localStorage.clear();
    delete window.__VARROA_TELEMETRY__;
  });

  it("sends to the BFF with the session token of that moment", async () => {
    const again = await start(1);
    again();
    expect(exporters).toHaveLength(1);

    const { url, headers } = exporters[0] as ExporterConfig;
    expect(url).toBe("/api/v1/otel/v1/traces");
    await expect(headers()).resolves.toEqual({});
    localStorage.setItem("varroa_id_token", "session-token");
    await expect(headers()).resolves.toEqual({ Authorization: "Bearer session-token" });
  });

  it.each([[1, true], [0, false]])("records a span at the sampler ratio %d: %s", async (ratio, recorded) => {
    await start(ratio);
    expect(trace.getTracer("test").startSpan("probe").isRecording()).toBe(recorded);
  });
});
