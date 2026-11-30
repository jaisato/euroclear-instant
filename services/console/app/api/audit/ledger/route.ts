import {
  extractValidTraceparent,
  fetchPaymentsApi,
  mapUpstreamFailure,
  MAX_AUDIT_BODY_BYTES,
  parseLimitQuery,
  relayJsonResponse,
} from "@/lib/upstream";

export const dynamic = "force-dynamic";

export async function GET(request: Request): Promise<Response> {
  const parsed = parseLimitQuery(request, 25, 100);
  if (!parsed.ok) {
    return parsed.response;
  }

  const traceparent = extractValidTraceparent(request);
  try {
    const upstream = await fetchPaymentsApi({
      method: "GET",
      path: `/v1/audit/ledger?limit=${parsed.limit}`,
      headers: traceparent ? { traceparent } : undefined,
      signal: request.signal,
    });
    return await relayJsonResponse(upstream, [], MAX_AUDIT_BODY_BYTES);
  } catch (err) {
    return mapUpstreamFailure(err, "payments-api");
  }
}
