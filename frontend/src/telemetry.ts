import {
  BatchSpanProcessor,
  ParentBasedSampler,
  TraceIdRatioBasedSampler,
  WebTracerProvider,
} from '@opentelemetry/sdk-trace-web';
import { OTLPTraceExporter } from '@opentelemetry/exporter-trace-otlp-http';
import { registerInstrumentations } from '@opentelemetry/instrumentation';
import { FetchInstrumentation } from '@opentelemetry/instrumentation-fetch';
import { DocumentLoadInstrumentation } from '@opentelemetry/instrumentation-document-load';
import { ZoneContextManager } from '@opentelemetry/context-zone';
import { resourceFromAttributes } from '@opentelemetry/resources';
import { ATTR_SERVICE_NAME } from '@opentelemetry/semantic-conventions';
import { BFF_BASE } from './api/client';
import { getToken } from './hooks/useApi';

let started = false;

/**
 * initTelemetry starts the spans of the dashboard, one time for each page
 * load. The caller has a signed-in user and `tracesEnabled`: the BFF refuses a
 * batch with no session, and it serves no span route while tracing is off.
 */
export function initTelemetry() {
  if (started) return;
  started = true;

  const exporter = new OTLPTraceExporter({
    url: `${BFF_BASE}/otel/v1/traces`,
    // An OIDC session is in the cookie. A local session is in the token.
    headers: async (): Promise<Record<string, string>> => {
      const token = getToken();
      return token ? { Authorization: `Bearer ${token}` } : {};
    },
  });

  const provider = new WebTracerProvider({
    resource: resourceFromAttributes({ [ATTR_SERVICE_NAME]: 'varroa-frontend' }),
    sampler: new ParentBasedSampler({
      root: new TraceIdRatioBasedSampler(window.__VARROA_TELEMETRY__?.samplerRatio ?? 1),
    }),
    spanProcessors: [new BatchSpanProcessor(exporter)],
  });

  provider.register({ contextManager: new ZoneContextManager() });

  registerInstrumentations({
    instrumentations: [
      new FetchInstrumentation({ propagateTraceHeaderCorsUrls: [/.+/] }),
      new DocumentLoadInstrumentation(),
    ],
  });
}
