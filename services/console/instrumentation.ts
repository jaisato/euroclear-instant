/**
 * Next.js 16 instrumentation hook announcing OpenTelemetry readiness at server boot.
 */
function sanitizeEndpoint(raw: string): string {
  try {
    const url = new URL(raw);
    url.username = "";
    url.password = "";
    url.search = "";
    url.hash = "";
    return url.toString().replace(/\/+$/, "");
  } catch {
    return "<invalid>";
  }
}

export function register(): void {
  const endpoint = process.env.OTEL_EXPORTER_OTLP_ENDPOINT?.trim();
  if (process.env.NEXT_RUNTIME === "nodejs" && endpoint) {
    console.info(
      JSON.stringify({
        service: "console",
        msg: "opentelemetry BFF trace exporter configured",
        otlp_endpoint: sanitizeEndpoint(endpoint),
      }),
    );
  }
}
