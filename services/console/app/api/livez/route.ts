import { getServiceInfo } from "@/lib/config";

// Liveness probe for Kubernetes / Docker healthchecks.
export const dynamic = "force-dynamic";

export function GET(): Response {
  const { service, version } = getServiceInfo();
  return Response.json(
    { status: "ok", service, version },
    { headers: { "Cache-Control": "no-store" } },
  );
}
