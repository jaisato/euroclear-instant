/**
 * Lightweight OpenTelemetry W3C Trace Context and OTLP/HTTP span exporter
 * for the EuroClear Instant Next.js BFF.
 *
 * Uses Web Crypto (`crypto.getRandomValues`) and native `fetch` with zero
 * third-party runtime dependencies so traceparent headers propagate end-to-end
 * from the Console BFF -> payments-api -> vop-service / Temporal / Redpanda.
 */

const TRACEPARENT_RE = /^00-([0-9a-f]{32})-([0-9a-f]{16})-([0-9a-f]{2})$/;
const ZERO_TRACE_ID = "00000000000000000000000000000000";
const ZERO_SPAN_ID = "0000000000000000";

export type SpanContext = {
  traceId: string;
  parentSpanId?: string;
  spanId: string;
  traceFlags: string;
  traceparent: string;
};

function randomHex(bytes: number): string {
  const buf = new Uint8Array(bytes);
  globalThis.crypto.getRandomValues(buf);
  return Array.from(buf, (b) => b.toString(16).padStart(2, "0")).join("");
}

/** Parses a W3C traceparent header or starts a fresh root trace context. */
export function startChildSpanContext(incoming?: string): SpanContext {
  const spanId = randomHex(8);
  const trimmed = incoming?.trim();
  if (trimmed) {
    const match = TRACEPARENT_RE.exec(trimmed);
    if (match && match[1] !== ZERO_TRACE_ID && match[2] !== ZERO_SPAN_ID) {
      const traceId = match[1]!;
      const parentSpanId = match[2]!;
      const traceFlags = match[3]!;
      return {
        traceId,
        parentSpanId,
        spanId,
        traceFlags,
        traceparent: `00-${traceId}-${spanId}-${traceFlags}`,
      };
    }
  }
  const traceId = randomHex(16);
  const traceFlags = "01";
  return {
    traceId,
    spanId,
    traceFlags,
    traceparent: `00-${traceId}-${spanId}-${traceFlags}`,
  };
}

export type OtlpSpanInput = {
  span: SpanContext;
  name: string;
  method: string;
  path: string;
  statusCode: number;
  startMs: number;
  endMs: number;
};

/**
 * Best-effort export of a completed BFF client span to `${OTEL_EXPORTER_OTLP_ENDPOINT}/v1/traces`.
 * Never throws so observability outages cannot degrade user requests.
 */
export async function exportBffSpan(
  input: OtlpSpanInput,
  endpoint = process.env.OTEL_EXPORTER_OTLP_ENDPOINT,
): Promise<boolean> {
  const base = endpoint?.trim().replace(/\/+$/, "");
  if (!base || (!base.startsWith("http://") && !base.startsWith("https://"))) {
    return false;
  }

  const otlpSpan: Record<string, unknown> = {
    traceId: input.span.traceId,
    spanId: input.span.spanId,
    name: input.name,
    kind: 3, // SPAN_KIND_CLIENT
    startTimeUnixNano: String(BigInt(Math.round(input.startMs)) * 1_000_000n),
    endTimeUnixNano: String(BigInt(Math.round(input.endMs)) * 1_000_000n),
    attributes: [
      { key: "http.request.method", value: { stringValue: input.method } },
      { key: "url.path", value: { stringValue: input.path } },
      { key: "http.response.status_code", value: { intValue: String(input.statusCode) } },
    ],
  };
  if (input.span.parentSpanId) {
    otlpSpan.parentSpanId = input.span.parentSpanId;
  }

  const payload = {
    resourceSpans: [
      {
        resource: {
          attributes: [
            { key: "service.name", value: { stringValue: "console" } },
            {
              key: "deployment.environment.name",
              value: { stringValue: process.env.APP_ENV || "local" },
            },
          ],
        },
        scopeSpans: [
          {
            scope: { name: "euroclear-instant/console" },
            spans: [otlpSpan],
          },
        ],
      },
    ],
  };

  try {
    const res = await fetch(`${base}/v1/traces`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
      cache: "no-store",
      signal: AbortSignal.timeout(1_000),
    });
    return res.ok;
  } catch {
    return false;
  }
}
