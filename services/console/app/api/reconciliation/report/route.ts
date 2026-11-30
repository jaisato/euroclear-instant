import {
  extractValidTraceparent,
  fetchReconApi,
  mapUpstreamFailure,
  MAX_AUDIT_BODY_BYTES,
  relayJsonResponse,
} from "@/lib/upstream";

export const dynamic = "force-dynamic";

export async function GET(request: Request): Promise<Response> {
  const traceparent = extractValidTraceparent(request);
  try {
    const upstream = await fetchReconApi({
      method: "GET",
      path: "/v1/reconciliation/report",
      headers: traceparent ? { traceparent } : undefined,
      signal: request.signal,
    });
    return await relayJsonResponse(upstream, [], MAX_AUDIT_BODY_BYTES);
  } catch (err) {
    return mapUpstreamFailure(err, "reconciliation");
  }
}
