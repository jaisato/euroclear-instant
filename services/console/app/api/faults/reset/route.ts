import {
  extractValidTraceparent,
  fetchBankSimulatorApi,
  mapUpstreamFailure,
  relayJsonResponse,
} from "@/lib/upstream";

export const dynamic = "force-dynamic";

export async function POST(request: Request): Promise<Response> {
  const traceparent = extractValidTraceparent(request);
  try {
    const upstream = await fetchBankSimulatorApi({
      method: "POST",
      path: "/admin/reset",
      headers: traceparent ? { traceparent } : undefined,
      signal: request.signal,
    });
    return await relayJsonResponse(upstream);
  } catch (err) {
    return mapUpstreamFailure(err, "bank-simulator");
  }
}
