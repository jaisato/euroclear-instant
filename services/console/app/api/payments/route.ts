import {
  extractValidTraceparent,
  fetchPaymentsApi,
  mapUpstreamFailure,
  problemResponse,
  readBoundedJsonObject,
  relayJsonResponse,
} from "@/lib/upstream";
import type { CreatePaymentRequest } from "@/lib/types";

export const dynamic = "force-dynamic";

export async function POST(request: Request): Promise<Response> {
  const idempotencyKey = request.headers.get("Idempotency-Key")?.trim() ?? "";
  if (idempotencyKey.length === 0 || idempotencyKey.length > 128) {
    return problemResponse(
      422,
      "validation_error",
      "Idempotency-Key header (1..128 chars) is required",
    );
  }

  const parsed = await readBoundedJsonObject(request);
  if (!parsed.ok) {
    return parsed.response;
  }

  const record = parsed.data;
  const debtorAccountId =
    typeof record.debtor_account_id === "string" ? record.debtor_account_id.trim() : "";
  const creditorIban = typeof record.creditor_iban === "string" ? record.creditor_iban.trim() : "";
  const creditorBic = typeof record.creditor_bic === "string" ? record.creditor_bic.trim() : "";
  const creditorName = typeof record.creditor_name === "string" ? record.creditor_name.trim() : "";
  const amountMinor = record.amount_minor;
  const currency = typeof record.currency === "string" ? record.currency.trim().toUpperCase() : "";
  const endToEndId = typeof record.end_to_end_id === "string" ? record.end_to_end_id.trim() : "";
  const remittanceInfo =
    typeof record.remittance_info === "string" ? record.remittance_info.trim() : "";

  if (
    !debtorAccountId ||
    !creditorIban ||
    !creditorBic ||
    !creditorName ||
    typeof amountMinor !== "number" ||
    !Number.isSafeInteger(amountMinor) ||
    amountMinor <= 0 ||
    currency !== "EUR" ||
    !endToEndId
  ) {
    return problemResponse(
      422,
      "validation_error",
      "debtor_account_id, creditor_iban, creditor_bic, creditor_name, positive integer amount_minor, currency=EUR, and end_to_end_id are required",
    );
  }

  const payload: CreatePaymentRequest = {
    debtor_account_id: debtorAccountId,
    creditor_iban: creditorIban,
    creditor_bic: creditorBic,
    creditor_name: creditorName,
    amount_minor: amountMinor,
    currency: "EUR",
    end_to_end_id: endToEndId,
    ...(remittanceInfo ? { remittance_info: remittanceInfo } : {}),
  };

  const headers: Record<string, string> = {
    "Idempotency-Key": idempotencyKey,
  };
  const traceParent = extractValidTraceparent(request);
  if (traceParent) {
    headers.traceparent = traceParent;
  }

  try {
    const upstream = await fetchPaymentsApi({
      method: "POST",
      path: "/v1/payments",
      body: payload,
      headers,
      signal: request.signal,
    });
    return await relayJsonResponse(upstream, ["Idempotent-Replay"]);
  } catch (err) {
    return mapUpstreamFailure(err);
  }
}
