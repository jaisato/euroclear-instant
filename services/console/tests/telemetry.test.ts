import { afterEach, describe, expect, it, vi } from "vitest";
import { register } from "@/instrumentation";
import {
  exportBffSpan,
  normalizeSpanPath,
  parseValidTraceparent,
  startChildSpanContext,
} from "@/lib/telemetry";

describe("telemetry", () => {
  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllEnvs();
  });

  it("derives a child span from a valid W3C traceparent and rejects invalid inputs", () => {
    const incoming = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";
    expect(parseValidTraceparent(incoming)).toBe(incoming);
    expect(
      parseValidTraceparent("00-00000000000000000000000000000000-00f067aa0ba902b7-01"),
    ).toBeUndefined();
    expect(parseValidTraceparent(undefined)).toBeUndefined();

    const child = startChildSpanContext(incoming);
    expect(child.traceId).toBe("4bf92f3577b34da6a3ce929d0e0e4736");
    expect(child.parentSpanId).toBe("00f067aa0ba902b7");
    expect(child.spanId).not.toBe("00f067aa0ba902b7");
    expect(child.traceparent).toBe(`00-${child.traceId}-${child.spanId}-01`);

    const root = startChildSpanContext(
      "00-00000000000000000000000000000000-00f067aa0ba902b7-01",
    );
    expect(root.parentSpanId).toBeUndefined();
    expect(root.traceparent).toMatch(/^00-[0-9a-f]{32}-[0-9a-f]{16}-01$/);

    const fresh = startChildSpanContext(undefined);
    expect(fresh.parentSpanId).toBeUndefined();
    expect(fresh.traceparent).toMatch(/^00-[0-9a-f]{32}-[0-9a-f]{16}-01$/);
  });

  it("normalizes UUID path segments to low-cardinality :id placeholders", () => {
    expect(
      normalizeSpanPath("/v1/payments/11111111-2222-4333-8444-555555555555?limit=10"),
    ).toBe("/v1/payments/:id");
    expect(
      normalizeSpanPath("/v1/accounts/11111111-2222-4333-8444-555555555555/ledger"),
    ).toBe("/v1/accounts/:id/ledger");
  });

  it("exports sampled OTLP/HTTP JSON spans, skips unsampled/invalid endpoints, and marks errors", async () => {
    const span = startChildSpanContext(
      "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
    );
    expect(
      await exportBffSpan(
        { span, name: "bff.vop", method: "POST", path: "/v1/vop", statusCode: 200, startMs: 1000, endMs: 1012 },
        "",
      ),
    ).toBe(false);
    expect(
      await exportBffSpan(
        { span, name: "bff.vop", method: "POST", path: "/v1/vop", statusCode: 200, startMs: 1000, endMs: 1012 },
        "ftp://otel-lgtm:4318",
      ),
    ).toBe(false);
    expect(
      await exportBffSpan(
        { span, name: "bff.vop", method: "POST", path: "/v1/vop", statusCode: 200, startMs: 1000, endMs: 1012 },
        "not-a-url",
      ),
    ).toBe(false);

    const unsampled = startChildSpanContext(
      "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00",
    );
    expect(
      await exportBffSpan(
        { span: unsampled, name: "bff.vop", method: "POST", path: "/v1/vop", statusCode: 200, startMs: 1000, endMs: 1012 },
        "http://otel-lgtm:4318",
      ),
    ).toBe(false);

    const fetchMock = vi.fn().mockResolvedValue(new Response("{}", { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);
    const ok = await exportBffSpan(
      {
        span,
        name: "bff POST /v1/vop",
        method: "POST",
        path: "/v1/vop",
        statusCode: 503,
        startMs: 1000,
        endMs: 1012,
        error: true,
      },
      "http://otel-lgtm:4318/",
    );
    expect(ok).toBe(true);
    expect(fetchMock).toHaveBeenCalledWith(
      "http://otel-lgtm:4318/v1/traces",
      expect.objectContaining({ method: "POST", redirect: "manual" }),
    );
    const body = JSON.parse(String(fetchMock.mock.calls[0]?.[1]?.body));
    expect(body.resourceSpans[0].scopeSpans[0].spans[0].status).toEqual({ code: 2 });

    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new Error("connection refused")));
    expect(
      await exportBffSpan(
        { span, name: "bff.vop", method: "POST", path: "/v1/vop", statusCode: 502, startMs: 1000, endMs: 1012 },
        "http://otel-lgtm:4318",
      ),
    ).toBe(false);
  });

  it("logs sanitized instrumentation readiness only in nodejs runtime with endpoint set", () => {
    const infoSpy = vi.spyOn(console, "info").mockImplementation(() => {});
    vi.stubEnv("NEXT_RUNTIME", "nodejs");
    vi.stubEnv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://user:secret@otel-lgtm:4318/?token=xyz");
    register();
    expect(infoSpy).toHaveBeenCalledTimes(1);
    const logged = String(infoSpy.mock.calls[0]?.[0]);
    expect(logged).toContain("http://otel-lgtm:4318");
    expect(logged).not.toContain("secret");
    expect(logged).not.toContain("token=xyz");

    vi.stubEnv("OTEL_EXPORTER_OTLP_ENDPOINT", "not-a-valid-url");
    register();
    expect(infoSpy).toHaveBeenCalledTimes(2);
    expect(String(infoSpy.mock.calls[1]?.[0])).toContain("<invalid>");

    vi.stubEnv("OTEL_EXPORTER_OTLP_ENDPOINT", "");
    register();
    expect(infoSpy).toHaveBeenCalledTimes(2);
  });
});
