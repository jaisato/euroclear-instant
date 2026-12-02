import { afterEach, describe, expect, it, vi } from "vitest";
import { register } from "@/instrumentation";
import { exportBffSpan, startChildSpanContext } from "@/lib/telemetry";

describe("telemetry", () => {
  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllEnvs();
  });

  it("derives a child span from a valid W3C traceparent and rejects invalid inputs", () => {
    const incoming = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";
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

  it("exports OTLP/HTTP JSON spans when configured and fails open on error", async () => {
    const span = startChildSpanContext(
      "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
    );
    expect(
      await exportBffSpan(
        { span, name: "bff.vop", method: "POST", path: "/v1/vop", statusCode: 200, startMs: 1000, endMs: 1012 },
        "",
      ),
    ).toBe(false);

    const fetchMock = vi.fn().mockResolvedValue(new Response("{}", { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);
    const ok = await exportBffSpan(
      { span, name: "bff.vop", method: "POST", path: "/v1/vop", statusCode: 200, startMs: 1000, endMs: 1012 },
      "http://otel-lgtm:4318/",
    );
    expect(ok).toBe(true);
    expect(fetchMock).toHaveBeenCalledWith(
      "http://otel-lgtm:4318/v1/traces",
      expect.objectContaining({ method: "POST" }),
    );

    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new Error("connection refused")));
    expect(
      await exportBffSpan(
        { span, name: "bff.vop", method: "POST", path: "/v1/vop", statusCode: 502, startMs: 1000, endMs: 1012 },
        "http://otel-lgtm:4318",
      ),
    ).toBe(false);
  });

  it("logs instrumentation readiness only in nodejs runtime with endpoint set", () => {
    const infoSpy = vi.spyOn(console, "info").mockImplementation(() => {});
    vi.stubEnv("NEXT_RUNTIME", "nodejs");
    vi.stubEnv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://otel-lgtm:4318");
    register();
    expect(infoSpy).toHaveBeenCalledTimes(1);

    vi.stubEnv("OTEL_EXPORTER_OTLP_ENDPOINT", "");
    register();
    expect(infoSpy).toHaveBeenCalledTimes(1);
  });
});
