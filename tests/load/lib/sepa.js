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

/**
 * Generates a collision-free ISO 20022 EndToEndId (<= 35 chars) and Idempotency-Key.
 */
export function uniquePaymentRefs(prefix, runId) {
  const vu = exec.vu.idInTest;
  const iter = exec.scenario.iterationInTest;
  const tag = `${prefix}-${runId}-${vu}-${iter}`;
  return {
    idempotencyKey: `idem-${tag}`,
    endToEndId: tag.slice(0, 35),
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
      const body = res.json();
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
