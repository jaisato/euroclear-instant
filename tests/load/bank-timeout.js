import http from "k6/http";
import { check } from "k6";
import { Counter, Rate, Trend } from "k6/metrics";
import exec from "k6/execution";
import {
  PARTITION_BENEFICIARY,
  TIMEOUT_12S_BENEFICIARY,
  formatSummary,
  initiatePayment,
  parseDebtorIds,
  pollPaymentResolution,
  uniquePaymentRefs,
} from "./lib/sepa.js";

const API_BASE_URL = (__ENV.API_BASE_URL || "http://127.0.0.1:28080").replace(/\/+$/, "");
const BANK_SIM_URL = (__ENV.BANK_SIM_URL || "http://127.0.0.1:28082").replace(/\/+$/, "");
const ITERATIONS_PER_SCENARIO = Number.parseInt(__ENV.TIMEOUT_ITERATIONS || "10", 10);
const VUS_PER_SCENARIO = Number.parseInt(__ENV.TIMEOUT_VUS || "5", 10);
const SUMMARY_JSON_PATH = __ENV.SUMMARY_JSON_PATH || "";
const RUN_ID = (__ENV.RUN_ID || String(Date.now())).slice(-8);

const DEBTOR_IDS = parseDebtorIds(__ENV.LOAD_ACCOUNTS_JSON || "");

const paymentInitDuration = new Trend("sepa_payment_init_ms", true);
const e2eSettlementDuration = new Trend("sepa_e2e_settlement_ms", true);
const revertedBefore10s = new Rate("sepa_reverted_before_10s");
const timeout12sSlaGuarded = new Rate("sepa_timeout12s_sla_guarded");
const duplicateOrErrorCount = new Counter("sepa_timeout_errors_total");

export const options = {
  summaryTrendStats: ["avg", "min", "med", "p(90)", "p(95)", "p(99)", "p(99.9)", "max"],
  setupTimeout: "30s",
  teardownTimeout: "30s",
  scenarios: {
    // 1. Receiving bank drops pacs.008 -> pacs.028 confirms unknown -> 100% reverted < 10 s.
    partition_reversion_before_10s: {
      executor: "shared-iterations",
      exec: "partitionReversion",
      vus: VUS_PER_SCENARIO,
      iterations: ITERATIONS_PER_SCENARIO,
      maxDuration: "90s",
    },
    // 2. Receiving bank hangs 12 s (> 10 s SLA) -> Temporal marks uncertain before 10 s
    //    and reconciles late ACCP via pacs.028 + pacs.004 return without duplicates.
    timeout_12s_sla_protection: {
      executor: "shared-iterations",
      exec: "timeout12sProtection",
      vus: VUS_PER_SCENARIO,
      iterations: ITERATIONS_PER_SCENARIO,
      maxDuration: "120s",
    },
  },
  thresholds: {
    sepa_reverted_before_10s: ["rate==1"],
    sepa_timeout12s_sla_guarded: ["rate==1"],
    sepa_timeout_errors_total: ["count==0"],
  },
};

export function setup() {
  const policy = {
    mode: "accept",
    by_bic: {
      [PARTITION_BENEFICIARY.bic]: {
        mode: "partition",
        latency_ms: 1500,
      },
      [TIMEOUT_12S_BENEFICIARY.bic]: {
        mode: "timeout_12s",
        latency_ms: 12000,
      },
    },
  };
  const res = http.put(`${BANK_SIM_URL}/admin/faults`, JSON.stringify(policy), {
    headers: { "Content-Type": "application/json" },
    timeout: "5s",
  });
  if (res.status !== 200) {
    throw new Error(`failed to configure bank-simulator faults: ${res.status} ${res.body}`);
  }
  return { configured: true };
}

export function partitionReversion() {
  const iter = exec.scenario.iterationInTest;
  const debtorId = DEBTOR_IDS[iter % DEBTOR_IDS.length];
  const refs = uniquePaymentRefs("k6p", RUN_ID);
  const startedAtMs = Date.now();

  const payRes = initiatePayment(API_BASE_URL, debtorId, PARTITION_BENEFICIARY, 2500, refs);
  paymentInitDuration.add(payRes.timings.duration);
  if (payRes.status !== 201) {
    duplicateOrErrorCount.add(1);
    revertedBefore10s.add(0);
    return;
  }

  // Send an intentional duplicate retry with the exact same Idempotency-Key
  // to verify 0 duplicate payments under fault conditions.
  const replayRes = initiatePayment(API_BASE_URL, debtorId, PARTITION_BENEFICIARY, 2500, refs);
  const replayOk = check(replayRes, {
    "idempotent replay returns 201": (r) => r.status === 201,
    "idempotent replay returns same payment id": (r) =>
      r.status === 201 && r.json("id") === payRes.json("id"),
    "idempotent replay sets header": (r) => r.headers["Idempotent-Replay"] === "true",
  });
  if (!replayOk) {
    duplicateOrErrorCount.add(1);
  }

  const paymentId = payRes.json("id");
  const outcome = pollPaymentResolution(API_BASE_URL, paymentId, startedAtMs, 10000, 0.25);
  e2eSettlementDuration.add(outcome.durationMs);

  const ok = check(outcome, {
    "partitioned payment reverted": (o) => o.status === "reverted",
    "reverted strictly before 10s": (o) => o.durationMs < 10000,
  });
  revertedBefore10s.add(ok ? 1 : 0);
  if (!ok) {
    duplicateOrErrorCount.add(1);
  }
}

export function timeout12sProtection() {
  const iter = exec.scenario.iterationInTest;
  const debtorId = DEBTOR_IDS[(iter + 10) % DEBTOR_IDS.length];
  const refs = uniquePaymentRefs("k6t", RUN_ID);
  const startedAtMs = Date.now();

  const payRes = initiatePayment(API_BASE_URL, debtorId, TIMEOUT_12S_BENEFICIARY, 3500, refs);
  paymentInitDuration.add(payRes.timings.duration);
  if (payRes.status !== 201) {
    duplicateOrErrorCount.add(1);
    timeout12sSlaGuarded.add(0);
    return;
  }

  const paymentId = payRes.json("id");
  // Wait up to 25s so Temporal's 10s SLA deadline fires (marking uncertain < 10s),
  // followed by pacs.028 reconciliation once the bank commits late at 12s.
  const outcome = pollPaymentResolution(API_BASE_URL, paymentId, startedAtMs, 25000, 0.3);
  e2eSettlementDuration.add(outcome.durationMs);

  const ok = check(outcome, {
    "timeout_12s resolved cleanly": (o) => o.status === "reverted" || o.status === "settled",
    "timeout_12s protected by <10s SLA deadline": (o) =>
      o.leftReservedMs !== null && o.leftReservedMs < 10000,
  });
  timeout12sSlaGuarded.add(ok ? 1 : 0);
  if (!ok) {
    duplicateOrErrorCount.add(1);
  }
}

export function teardown() {
  const res = http.put(
    `${BANK_SIM_URL}/admin/faults`,
    JSON.stringify({ mode: "accept" }),
    {
      headers: { "Content-Type": "application/json" },
      timeout: "5s",
    },
  );
  if (res.status !== 200) {
    throw new Error(`failed to restore bank-simulator accept policy: ${res.status} ${res.body}`);
  }
}

export function handleSummary(data) {
  return formatSummary("bank-timeout-12s", data, SUMMARY_JSON_PATH);
}
