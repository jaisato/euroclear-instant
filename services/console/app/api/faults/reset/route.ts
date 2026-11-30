import { fetchBankSimulatorApi, mapUpstreamFailure, relayJsonResponse } from "@/lib/upstream";

export const dynamic = "force-dynamic";

export async function POST(request: Request): Promise<Response> {
  try {
    const upstream = await fetchBankSimulatorApi({
      method: "POST",
      path: "/admin/reset",
      signal: request.signal,
    });
    return await relayJsonResponse(upstream);
  } catch (err) {
    return mapUpstreamFailure(err, "bank-simulator");
  }
}
