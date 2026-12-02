import { check } from "k6";
import { Counter, Rate, Trend } from "k6/metrics";
import exec from "k6/execution";
import {
  BENEFICIARIES,
  formatSummary,
  initiatePayment,
  parseDebtorIds,
  parsePositiveInt,
  parseUnitRate,
  pollPaymentResolution,
  uniquePaymentRefs,
  verifyVoP,
} from "./lib/sepa.js";

const API_BASE_URL = (__ENV.API_BASE_URL || "http://127.0.0.1:28080").replace(/\/+$/, "");
const SMOKE = __ENV.SMOKE === "1" || __ENV.SMOKE === "true";
const TPS = parsePositiveInt(__ENV.TPS, SMOKE ? 20 : 300, "TPS");
const DURATION = __ENV.DURATION || (SMOKE ? "15s" : "10m");
const PRE_ALLOCATED_VUS = parsePositiveInt(
  __ENV.PRE_ALLOCATED_VUS,
  SMOKE ? 16 : 64,
  "PRE_ALLOCATED_VUS",
);
const MAX_VUS = Math.max(
  PRE_ALLOCATED_VUS,
  parsePositiveInt(__ENV.MAX_VUS, SMOKE ? 64 : 256, "MAX_VUS"),
);
const P999_TARGET_MS = parsePositiveInt(__ENV.P999_TARGET_MS, 250, "P999_TARGET_MS");
const CHECK_VOP = (__ENV.CHECK_VOP || "true") !== "false";
const POLL_SAMPLE_RATE = parseUnitRate(
  __ENV.POLL_SAMPLE_RATE,
  TPS <= 50 ? 1.0 : 0.1,
  "POLL_SAMPLE_RATE",
);
const SUMMARY_JSON_PATH = __ENV.SUMMARY_JSON_PATH || "";
const RUN_ID = __ENV.RUN_ID || String(Date.now());

const DEBTOR_IDS = parseDebtorIds(__ENV.LOAD_ACCOUNTS_JSON || "");

const paymentInitDuration = new Trend("sepa_payment_init_ms", true);
const vopDuration = new Trend("sepa_vop_duration_ms", true);
const e2eSettlementDuration = new Trend("sepa_e2e_settlement_ms", true);
const paymentErrors = new Rate("sepa_payment_errors");
const settledPayments = new Counter("sepa_settled_payments_total");

export const options = {
  summaryTrendStats: ["avg", "min", "med", "p(90)", "p(95)", "p(99)", "p(99.9)", "max"],
  scenarios: {
    sustained_sepa_instant: {
      executor: "constant-arrival-rate",
      rate: TPS,
      timeUnit: "1s",
      duration: DURATION,
      preAllocatedVUs: PRE_ALLOCATED_VUS,
      maxVUs: MAX_VUS,
      gracefulStop: "20s",
    },
  },
  thresholds: {
    http_req_failed: ["rate<0.001"],
    sepa_payment_errors: ["rate<0.001"],
    sepa_payment_init_ms: [
      "p(50)<50",
      "p(95)<150",
      "p(99)<200",
      `p(99.9)<${P999_TARGET_MS}`,
    ],
    ...(CHECK_VOP ? { sepa_vop_duration_ms: ["p(99)<100"] } : {}),
    ...(POLL_SAMPLE_RATE > 0 ? { sepa_e2e_settlement_ms: ["p(99)<5000"] } : {}),
  },
};

export function setup() {
  // Warm up pgxpool, Redis sanctions cache and Temporal gRPC channel before timed measurement,
  // failing fast if the target stack is unhealthy (e.g., 503 sanctions_unavailable).
  if (CHECK_VOP) {
    const vopRes = verifyVoP(API_BASE_URL, BENEFICIARIES[0]);
    if (vopRes.status !== 200) {
      throw new Error(`warmup VoP failed: HTTP ${vopRes.status} ${vopRes.body}`);
    }
  }
  const safeRun = String(RUN_ID).replace(/[^A-Za-z0-9]/g, "").slice(-8) || "0";
  const warmupRefs = {
    idempotencyKey: `idem-k6w-${safeRun}`,
    endToEndId: `k6w-${safeRun}`,
  };
  const payRes = initiatePayment(API_BASE_URL, DEBTOR_IDS[0], BENEFICIARIES[0], 100, warmupRefs);
  if (payRes.status !== 201) {
    throw new Error(`warmup payment failed: HTTP ${payRes.status} ${payRes.body}`);
  }
}

export default function () {
  const iter = exec.scenario.iterationInTest;
  const debtorId = DEBTOR_IDS[iter % DEBTOR_IDS.length];
  const beneficiary = BENEFICIARIES[iter % BENEFICIARIES.length];
  // EUR 1.00 .. EUR 26.00 (below the EUR 5,000 HIGH_VALUE_TRANSFER threshold per transfer;
  // high-velocity fraud rules remain active asynchronously via Redpanda CDC).
  const amountMinor = 100 + (iter % 2500);

  if (CHECK_VOP) {
    const vopRes = verifyVoP(API_BASE_URL, beneficiary);
    vopDuration.add(vopRes.timings.duration);
    const vopOk = check(vopRes, {
      "vop status is 200": (r) => r.status === 200,
      "vop outcome is MTCH": (r) => r.status === 200 && r.json("outcome") === "MTCH",
    });
    if (!vopOk) {
      paymentErrors.add(1);
      return;
    }
  }

  const refs = uniquePaymentRefs("k6s", RUN_ID);
  const startedAtMs = Date.now();
  const payRes = initiatePayment(API_BASE_URL, debtorId, beneficiary, amountMinor, refs);
  paymentInitDuration.add(payRes.timings.duration);

  const created = check(payRes, {
    "payment status is 201": (r) => r.status === 201,
    "payment id present": (r) => r.status === 201 && Boolean(r.json("id")),
  });
  if (!created) {
    paymentErrors.add(1);
    return;
  }

  const shouldPoll =
    POLL_SAMPLE_RATE >= 1.0 || (POLL_SAMPLE_RATE > 0 && Math.random() < POLL_SAMPLE_RATE);
  if (shouldPoll) {
    const paymentId = payRes.json("id");
    const outcome = pollPaymentResolution(API_BASE_URL, paymentId, startedAtMs, 10000, 0.15);
    e2eSettlementDuration.add(outcome.durationMs);
    const settledOk = check(outcome, {
      "payment settled": (o) => o.status === "settled",
      "settled under 10s SLA": (o) => o.durationMs < 10000,
    });
    if (settledOk) {
      settledPayments.add(1);
      paymentErrors.add(0);
    } else {
      paymentErrors.add(1);
    }
    return;
  }

  paymentErrors.add(0);
}

export function handleSummary(data) {
  return formatSummary(`sustained-${TPS}tps-${DURATION}`, data, SUMMARY_JSON_PATH);
}
