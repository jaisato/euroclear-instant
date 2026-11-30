import {
  extractValidTraceparent,
  fetchPaymentsApi,
  mapUpstreamFailure,
  problemResponse,
  readBoundedJsonObject,
  relayJsonResponse,
} from "@/lib/upstream";
import type { PartyType, VopRequest } from "@/lib/types";

export const dynamic = "force-dynamic";

const ALLOWED_PARTY_TYPES: ReadonlySet<PartyType> = new Set(["natural_person", "legal_entity"]);

export async function POST(request: Request): Promise<Response> {
  const parsed = await readBoundedJsonObject(request);
  if (!parsed.ok) {
    return parsed.response;
  }

  const record = parsed.data;
  const iban = typeof record.iban === "string" ? record.iban.trim() : "";
  const partyName = typeof record.party_name === "string" ? record.party_name.trim() : "";
  const partyTypeRaw =
    typeof record.party_type === "string" && record.party_type.trim() !== ""
      ? record.party_type.trim()
      : "natural_person";
  const bic = typeof record.bic === "string" ? record.bic.trim() : "";

  if (!iban || !partyName) {
    return problemResponse(422, "validation_error", "iban and party_name are required");
  }
  if (!ALLOWED_PARTY_TYPES.has(partyTypeRaw as PartyType)) {
    return problemResponse(
      422,
      "invalid_party_type",
      "party_type must be natural_person or legal_entity",
    );
  }

  const payload: VopRequest = {
    iban,
    party_name: partyName,
    party_type: partyTypeRaw as PartyType,
    ...(bic ? { bic } : {}),
  };

  const traceparent = extractValidTraceparent(request);
  try {
    const upstream = await fetchPaymentsApi({
      method: "POST",
      path: "/v1/vop",
      body: payload,
      headers: traceparent ? { traceparent } : undefined,
      signal: request.signal,
    });
    return await relayJsonResponse(upstream);
  } catch (err) {
    return mapUpstreamFailure(err);
  }
}
