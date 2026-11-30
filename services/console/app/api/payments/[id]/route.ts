import {
  extractValidTraceparent,
  fetchPaymentsApi,
  isValidUuid,
  mapUpstreamFailure,
  problemResponse,
  relayJsonResponse,
} from "@/lib/upstream";

export const dynamic = "force-dynamic";

type RouteContext = {
  params: Promise<{ id: string }>;
};

export async function GET(request: Request, context: RouteContext): Promise<Response> {
  const { id } = await context.params;
  if (!isValidUuid(id)) {
    return problemResponse(400, "invalid_id", "invalid payment UUID");
  }

  const traceparent = extractValidTraceparent(request);
  try {
    const upstream = await fetchPaymentsApi({
      method: "GET",
      path: `/v1/payments/${encodeURIComponent(id)}`,
      headers: traceparent ? { traceparent } : undefined,
      signal: request.signal,
    });
    return await relayJsonResponse(upstream);
  } catch (err) {
    return mapUpstreamFailure(err);
  }
}
