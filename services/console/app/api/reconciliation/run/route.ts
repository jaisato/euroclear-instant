import { fetchReconApi, mapUpstreamFailure, relayJsonResponse } from "@/lib/upstream";

export const dynamic = "force-dynamic";

export async function POST(request: Request): Promise<Response> {
  try {
    const upstream = await fetchReconApi({
      method: "POST",
      path: "/v1/reconciliation/run",
      signal: request.signal,
    });
    return await relayJsonResponse(upstream);
  } catch (err) {
    return mapUpstreamFailure(err, "reconciliation");
  }
}
