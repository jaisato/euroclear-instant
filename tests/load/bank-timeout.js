import http from "k6/http";
import { check } from "k6";
import { Counter, Rate, Trend } from "k6/metrics";
import exec from "k6/execution";
import {
  PARTITION_BENEFICIARY,
  TIMEOUT_12S_BENEFICIARY,
  formatSummary,
  getHeaderInsensitive,
  initiatePayment,
  parseDebtorIds,
  parsePositiveInt,
  pollPaymentResolution,
  uniquePaymentRefs,
} from "./lib/sepa.js";

const API_BASE_URL = (__ENV.API_BASE_URL || "http://127.0.0.1:28080").replace(/\/+$/, "");
const BANK_SIM_URL = (__ENV.BANK_SIM_URL || "http://127.0.0.1:28082").replace(/\/+$/, "");
const ITERATIONS_PER_SCENARIO = parsePositiveInt(__ENV.TIMEOUT_ITERATIONS, 10, "TIMEOUT_ITERATIONS");
const VUS_PER_SCENARIO = Math.min(
  ITERATIONS_PER_SCENARIO,
  parsePositiveInt(__ENV.TIMEOUT_VUS, 5, "TIMEOUT_VUS"),
);
const P999_TARGET_MS = parsePositiveInt(__ENV.P999_TARGET_MS, 250, "P999_TARGET_MS");
const SUMMARY_JSON_PATH = __ENV.SUMMARY_JSON_PATH || "";
const RUN_ID = __ENV.RUN_ID || String(Date.now());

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
    // 2. Receiving bank hangs 12 s (> 10 s SLA) -> SendPacs008 times out at 9 s, Temporal
    //    marks `uncertain` strictly before 10 s (keeping hold protected), and resolves via pacs.028.
    timeout_12s_sla_protection: {
      executor: "shared-iterations",
      exec: "timeout12sProtection",
      vus: VUS_PER_SCENARIO,
      iterations: ITERATIONS_PER_SCENARIO,
      maxDuration: "120s",
    },
  },
  thresholds: {
    http_req_failed: ["rate<0.001"],
    sepa_payment_init_ms: [`p(99.9)<${P999_TARGET_MS}`],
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

function verifyIdempotentReplay(debtorId, beneficiary, amountMinor, refs, originalId) {
  const replayRes = initiatePayment(API_BASE_URL, debtorId, beneficiary, amountMinor, refs);
  const replayOk = check(replayRes, {
    "idempotent replay returns 201": (r) => r.status === 201,
    "idempotent replay returns same payment id": (r) =>
      r.status === 201 && r.json("id") === originalId,
    "idempotent replay sets header": (r) =>
      getHeaderInsensitive(r.headers, "Idempotent-Replay") === "true",
  });
  if (!replayOk) {
    duplicateOrErrorCount.add(1);
  }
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

  const paymentId = payRes.json("id");
  verifyIdempotentReplay(debtorId, PARTITION_BENEFICIARY, 2500, refs, paymentId);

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
  verifyIdempotentReplay(debtorId, TIMEOUT_12S_BENEFICIARY, 3500, refs, paymentId);

  // Poll at 150 ms so the brief `uncertain` window (~9.0 s -> ~10.3 s) is observed
  // reliably, proving Temporal enforced the < 10 s SLA deadline rather than fast-path settling.
  const outcome = pollPaymentResolution(API_BASE_URL, paymentId, startedAtMs, 25000, 0.15);
  e2eSettlementDuration.add(outcome.durationMs);

  const ok = check(outcome, {
    "timeout_12s transitioned through uncertain": (o) => o.sawUncertain === true,
    "timeout_12s resolved cleanly": (o) => o.status === "reverted" || o.status === "settled",
    "timeout_12s SLA guard fired before 12s bank hang (8s..11.5s)": (o) =>
      o.leftReservedMs !== null && o.leftReservedMs >= 8000 && o.leftReservedMs < 11500,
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
