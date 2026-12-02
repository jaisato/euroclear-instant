/**
 * Next.js 16 instrumentation hook announcing OpenTelemetry readiness at server boot.
 */
export function register(): void {
  const endpoint = process.env.OTEL_EXPORTER_OTLP_ENDPOINT?.trim();
  if (process.env.NEXT_RUNTIME === "nodejs" && endpoint) {
    console.info(
      JSON.stringify({
        service: "console",
        msg: "opentelemetry BFF trace exporter configured",
        otlp_endpoint: endpoint,
      }),
    );
  }
}
