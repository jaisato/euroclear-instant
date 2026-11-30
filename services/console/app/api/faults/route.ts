import {
  extractValidTraceparent,
  fetchBankSimulatorApi,
  mapUpstreamFailure,
  problemResponse,
  readBoundedJsonObject,
  relayJsonResponse,
} from "@/lib/upstream";
import type { FaultMode, FaultPolicy, FaultRule } from "@/lib/types";

export const dynamic = "force-dynamic";

const ALLOWED_MODES: ReadonlySet<FaultMode> = new Set([
  "accept",
  "reject",
  "delay",
  "timeout_12s",
  "drop",
  "duplicate_ack",
  "partition",
]);
const REJECT_CODE_RE = /^[A-Z0-9]{4}$/;
const BIC_RE = /^[A-Z]{4}[A-Z]{2}[A-Z0-9]{2}([A-Z0-9]{3})?$/;

function parseRule(record: Record<string, unknown>): FaultRule | string {
  let modeRaw = "accept";
  if (record.mode !== undefined) {
    if (typeof record.mode !== "string") {
      return "mode must be a string";
    }
    const trimmed = record.mode.trim().toLowerCase();
    if (trimmed !== "") {
      modeRaw = trimmed;
    }
  }
  if (!ALLOWED_MODES.has(modeRaw as FaultMode)) {
    return `unknown fault mode "${modeRaw}"`;
  }

  const rule: FaultRule = { mode: modeRaw as FaultMode };

  if (record.latency_ms !== undefined) {
    if (
      typeof record.latency_ms !== "number" ||
      !Number.isInteger(record.latency_ms) ||
      record.latency_ms < 0 ||
      record.latency_ms > 60_000
    ) {
      return "latency_ms must be an integer between 0 and 60000";
    }
    rule.latency_ms = record.latency_ms;
  }

  if (record.reject_code !== undefined && record.reject_code !== "") {
    if (typeof record.reject_code !== "string") {
      return "reject_code must be a 4-character alphanumeric ISO code";
    }
    const code = record.reject_code.trim().toUpperCase();
    if (!REJECT_CODE_RE.test(code)) {
      return "reject_code must be 4 uppercase alphanumerics";
    }
    rule.reject_code = code;
  }

  if (record.failure_rate !== undefined) {
    if (
      typeof record.failure_rate !== "number" ||
      !Number.isFinite(record.failure_rate) ||
      record.failure_rate < 0 ||
      record.failure_rate > 1
    ) {
      return "failure_rate must be a number between 0 and 1";
    }
    rule.failure_rate = record.failure_rate;
  }

  return rule;
}

export async function GET(request: Request): Promise<Response> {
  const traceparent = extractValidTraceparent(request);
  try {
    const upstream = await fetchBankSimulatorApi({
      method: "GET",
      path: "/admin/faults",
      headers: traceparent ? { traceparent } : undefined,
      signal: request.signal,
    });
    return await relayJsonResponse(upstream);
  } catch (err) {
    return mapUpstreamFailure(err, "bank-simulator");
  }
}

export async function PUT(request: Request): Promise<Response> {
  const parsed = await readBoundedJsonObject(request);
  if (!parsed.ok) {
    return parsed.response;
  }

  const baseRule = parseRule(parsed.data);
  if (typeof baseRule === "string") {
    return problemResponse(422, "invalid_fault_policy", baseRule);
  }

  const policy: FaultPolicy = { ...baseRule };
  if (parsed.data.seed !== undefined) {
    if (typeof parsed.data.seed !== "number" || !Number.isSafeInteger(parsed.data.seed)) {
      return problemResponse(422, "invalid_fault_policy", "seed must be an integer");
    }
    policy.seed = parsed.data.seed;
  }

  if (parsed.data.by_bic !== undefined) {
    if (
      !parsed.data.by_bic ||
      typeof parsed.data.by_bic !== "object" ||
      Array.isArray(parsed.data.by_bic)
    ) {
      return problemResponse(422, "invalid_fault_policy", "by_bic must be a map of BIC -> rule");
    }
    const byBic: Record<string, FaultRule> = {};
    for (const [bicKey, rawRule] of Object.entries(parsed.data.by_bic as Record<string, unknown>)) {
      const bic = bicKey.trim().toUpperCase();
      if (!BIC_RE.test(bic) || !rawRule || typeof rawRule !== "object" || Array.isArray(rawRule)) {
        return problemResponse(422, "invalid_fault_policy", `invalid by_bic entry for "${bicKey}"`);
      }
      const rule = parseRule(rawRule as Record<string, unknown>);
      if (typeof rule === "string") {
        return problemResponse(422, "invalid_fault_policy", `by_bic[${bic}]: ${rule}`);
      }
      byBic[bic] = rule;
    }
    policy.by_bic = byBic;
  }

  const traceparent = extractValidTraceparent(request);
  try {
    const upstream = await fetchBankSimulatorApi({
      method: "PUT",
      path: "/admin/faults",
      body: policy,
      headers: traceparent ? { traceparent } : undefined,
      signal: request.signal,
    });
    return await relayJsonResponse(upstream);
  } catch (err) {
    return mapUpstreamFailure(err, "bank-simulator");
  }
}
