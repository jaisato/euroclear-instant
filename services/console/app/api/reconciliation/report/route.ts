import { fetchReconApi, mapUpstreamFailure, relayJsonResponse } from "@/lib/upstream";

export const dynamic = "force-dynamic";

export async function GET(request: Request): Promise<Response> {
  try {
    const upstream = await fetchReconApi({
      method: "GET",
      path: "/v1/reconciliation/report",
      signal: request.signal,
    });
    return await relayJsonResponse(upstream);
  } catch (err) {
    return mapUpstreamFailure(err, "reconciliation");
  }
}
