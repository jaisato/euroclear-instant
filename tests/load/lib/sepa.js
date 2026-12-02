import http from "k6/http";
import { sleep } from "k6";
import exec from "k6/execution";

/**
 * Multi-country SEPA Instant beneficiaries backed by vop-service's
 * SimulatedDirectory so EPC Verification of Payee returns deterministic MTCH.
 */
export const BENEFICIARIES = [
  {
    iban: "ES7921000813610123456789",
    bic: "CAIXESBBXXX",
    name: "María García López",
    party_type: "natural_person",
  },
  {
    iban: "DE89370400440532013000",
    bic: "COBADEFFXXX",
    name: "Jürgen Müller",
    party_type: "natural_person",
  },
  {
    iban: "FR7630006000011234567890189",
    bic: "BNPAFRPPXXX",
    name: "Société Générale Tech S.A.S.",
    party_type: "legal_entity",
  },
  {
    iban: "NL91ABNA0417164300",
    bic: "ABNANL2AXXX",
    name: "Bram van den Berg",
    party_type: "natural_person",
  },
];

export const PARTITION_BENEFICIARY = BENEFICIARIES[1]; // COBADEFFXXX
export const TIMEOUT_12S_BENEFICIARY = BENEFICIARIES[2]; // BNPAFRPPXXX

/** Parses a strictly positive integer environment variable with fallback. */
export function parsePositiveInt(raw, fallback, name) {
  if (raw === undefined || raw === null || String(raw).trim() === "") {
    return fallback;
  }
  const value = Number.parseInt(String(raw), 10);
  if (!Number.isFinite(value) || value <= 0) {
    throw new Error(`${name} must be a positive integer (got ${JSON.stringify(raw)})`);
  }
  return value;
}

/** Parses a probability/rate in [0, 1] with fallback. */
export function parseUnitRate(raw, fallback, name) {
  if (raw === undefined || raw === null || String(raw).trim() === "") {
    return fallback;
  }
  const value = Number.parseFloat(String(raw));
  if (!Number.isFinite(value) || value < 0 || value > 1) {
    throw new Error(`${name} must be a number in [0, 1] (got ${JSON.stringify(raw)})`);
  }
  return value;
}

/**
 * Parses debtor account UUIDs supplied via LOAD_ACCOUNTS_JSON (or opened file text).
 */
export function parseDebtorIds(rawJson) {
  if (!rawJson || !rawJson.trim()) {
    throw new Error(
      "LOAD_ACCOUNTS_JSON is required; run scripts/seed-load-accounts.sh first",
    );
  }
  const parsed = JSON.parse(rawJson);
  if (!Array.isArray(parsed) || parsed.length === 0) {
    throw new Error("LOAD_ACCOUNTS_JSON must be a non-empty JSON array of UUIDs");
  }
  return parsed;
}

/** Case-insensitive HTTP header lookup (compatible with HTTP/1.1 and HTTP/2). */
export function getHeaderInsensitive(headers, name) {
  const target = name.toLowerCase();
  for (const [k, v] of Object.entries(headers || {})) {
    if (k.toLowerCase() === target) {
      return Array.isArray(v) ? v[0] : v;
    }
  }
  return undefined;
}

/**
 * Generates a collision-free ISO 20022 EndToEndId (<= 35 chars, [A-Za-z0-9-] only)
 * and matching Idempotency-Key without ever truncating the iteration suffix.
 */
export function uniquePaymentRefs(prefix, runId) {
  const safePrefix = String(prefix).replace(/[^A-Za-z0-9]/g, "").slice(0, 4) || "k6";
  const safeRun = String(runId).replace(/[^A-Za-z0-9]/g, "").slice(-6) || "0";
  const vu = exec.vu.idInTest.toString(36);
  const iter = exec.scenario.iterationInTest.toString(36);
  const tag = `${safePrefix}-${safeRun}-${vu}-${iter}`;
  if (tag.length > 35) {
    throw new Error(`generated EndToEndId exceeds 35 chars: ${tag}`);
  }
  return {
    idempotencyKey: `idem-${tag}`,
    endToEndId: tag,
  };
}

/**
 * Calls POST /v1/vop on payments-api (which proxies to Rust vop-service).
 */
export function verifyVoP(apiBaseUrl, beneficiary) {
  const payload = JSON.stringify({
    iban: beneficiary.iban,
    party_name: beneficiary.name,
    party_type: beneficiary.party_type,
    bic: beneficiary.bic,
  });
  return http.post(`${apiBaseUrl}/v1/vop`, payload, {
    headers: { "Content-Type": "application/json" },
    tags: { endpoint: "vop_verify" },
    timeout: "3s",
  });
}

/**
 * Calls POST /v1/payments with an explicit Idempotency-Key.
 */
export function initiatePayment(apiBaseUrl, debtorId, beneficiary, amountMinor, refs) {
  const payload = JSON.stringify({
    debtor_account_id: debtorId,
    creditor_iban: beneficiary.iban,
    creditor_bic: beneficiary.bic,
    creditor_name: beneficiary.name,
    amount_minor: amountMinor,
    currency: "EUR",
    end_to_end_id: refs.endToEndId,
    remittance_info: "k6 SEPA Instant load test",
  });
  return http.post(`${apiBaseUrl}/v1/payments`, payload, {
    headers: {
      "Content-Type": "application/json",
      "Idempotency-Key": refs.idempotencyKey,
    },
    tags: { endpoint: "payments_create" },
    timeout: "5s",
  });
}

/**
 * Polls GET /v1/payments/{id} until status reaches `settled` or `reverted`
 * (or maxWaitMs elapses). Also records when the payment first leaves `reserved`
 * (important for verifying the 10-second SLA deadline on timeout_12s).
 */
export function pollPaymentResolution(
  apiBaseUrl,
  paymentId,
  startedAtMs,
  maxWaitMs = 15000,
  pollIntervalSec = 0.2,
) {
  let sawUncertain = false;
  let leftReservedAtMs = null;
  let lastStatus = "reserved";

  while (Date.now() - startedAtMs < maxWaitMs) {
    const res = http.get(`${apiBaseUrl}/v1/payments/${paymentId}`, {
      tags: { endpoint: "payments_get" },
      timeout: "3s",
    });
    if (res.status === 200) {
      let body = null;
      try {
        body = res.json();
      } catch {
        body = null;
      }
      lastStatus = body && body.status ? body.status : lastStatus;
      if (lastStatus !== "reserved" && leftReservedAtMs === null) {
        leftReservedAtMs = Date.now() - startedAtMs;
      }
      if (lastStatus === "uncertain") {
        sawUncertain = true;
      }
      if (lastStatus === "settled" || lastStatus === "reverted") {
        return {
          status: lastStatus,
          durationMs: Date.now() - startedAtMs,
          leftReservedMs: leftReservedAtMs ?? Date.now() - startedAtMs,
          sawUncertain,
        };
      }
    }
    sleep(pollIntervalSec);
  }

  return {
    status: lastStatus,
    durationMs: Date.now() - startedAtMs,
    leftReservedMs: leftReservedAtMs,
    sawUncertain,
  };
}

/**
 * Formats a concise metric summary table and optionally writes JSON output.
 */
export function formatSummary(scenarioName, data, summaryJsonPath) {
  const pick = (metricName, stat) => {
    const m = data.metrics[metricName];
    if (!m || !m.values || m.values[stat] === undefined) return "n/a";
    const val = m.values[stat];
    return typeof val === "number" ? val.toFixed(2) : String(val);
  };

  const lines = [
    `=== EuroClear Instant k6 Summary (${scenarioName}) ===`,
    `http_reqs:              ${pick("http_reqs", "count")} (${pick("http_reqs", "rate")} req/s)`,
    `http_req_failed:        ${pick("http_req_failed", "rate")}`,
    `dropped_iterations:     ${pick("dropped_iterations", "count")}`,
    `sepa_payment_errors:    ${pick("sepa_payment_errors", "rate")}`,
    `sepa_timeout_errors:    ${pick("sepa_timeout_errors_total", "count")}`,
    `payment_init (ms):      p50=${pick("sepa_payment_init_ms", "med")} p95=${pick("sepa_payment_init_ms", "p(95)")} p99=${pick("sepa_payment_init_ms", "p(99)")} p99.9=${pick("sepa_payment_init_ms", "p(99.9)")}`,
    `vop_verify (ms):        p50=${pick("sepa_vop_duration_ms", "med")} p95=${pick("sepa_vop_duration_ms", "p(95)")} p99=${pick("sepa_vop_duration_ms", "p(99)")}`,
    `e2e_settlement (ms):    p50=${pick("sepa_e2e_settlement_ms", "med")} p95=${pick("sepa_e2e_settlement_ms", "p(95)")} p99=${pick("sepa_e2e_settlement_ms", "p(99)")}`,
    `reverted_under_10s:     ${pick("sepa_reverted_before_10s", "rate")}`,
    `timeout12s_sla_guarded: ${pick("sepa_timeout12s_sla_guarded", "rate")}`,
    "",
  ];

  const out = { stdout: lines.join("\n") };
  if (summaryJsonPath) {
    out[summaryJsonPath] = JSON.stringify(
      {
        scenario: scenarioName,
        timestamp: new Date().toISOString(),
        metrics: data.metrics,
      },
      null,
      2,
    );
  }
  return out;
}
