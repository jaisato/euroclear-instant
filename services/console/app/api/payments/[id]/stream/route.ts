import { createPaymentStreamResponse } from "@/lib/payment-stream";
import { isValidUuid, problemResponse } from "@/lib/upstream";

export const dynamic = "force-dynamic";

type RouteContext = {
  params: Promise<{ id: string }>;
};

export async function GET(request: Request, context: RouteContext): Promise<Response> {
  const { id } = await context.params;
  if (!isValidUuid(id)) {
    return problemResponse(400, "invalid_id", "invalid payment UUID");
  }
  return createPaymentStreamResponse(id, request.signal);
}
