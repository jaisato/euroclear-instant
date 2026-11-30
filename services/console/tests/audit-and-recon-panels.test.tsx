import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import { FraudAndReconPanel } from "@/components/FraudAndReconPanel";
import { LedgerAuditPanel } from "@/components/LedgerAuditPanel";
import type { FraudAlert, LedgerAuditView, ReconciliationReport } from "@/lib/types";

const server = setupServer();

beforeAll(() => server.listen({ onUnhandledFrame: "error" }));
afterEach(() => server.resetHandlers());
afterAll(() => server.close());

const POPULATED_AUDIT: LedgerAuditView = {
  checked_at: "2026-11-30T10:00:00Z",
  invariants: {
    ok: true,
    total_postings_sum: 0,
    unbalanced_journals: 0,
    mismatched_account_heads: 0,
    negative_accounts: 0,
    mismatched_active_holds: 0,
  },
  accounts: [
    {
      id: "11111111-1111-4111-8111-111111111111",
      iban: "ES7921000813610123456789",
      bic: "CAIXESBBXXX",
      holder_name: "María García López",
      kind: "customer",
      available_minor: 37_500,
      held_minor: 12_500,
      last_seq: 3,
      updated_at: "2026-11-30T10:00:00Z",
    },
  ],
  postings: [
    {
      id: 1,
      journal_id: "22222222-2222-4222-8222-222222222222",
      reference: "hold:pay-1",
      description: "SEPA Instant hold",
      account_id: "11111111-1111-4111-8111-111111111111",
      account_seq: 2,
      amount_minor: -12_500,
      bucket: "available",
      created_at: "2026-11-30T10:00:00Z",
    },
  ],
  holds: [
    {
      id: "33333333-3333-4333-8333-333333333333",
      payment_id: "44444444-4444-4444-8444-444444444444",
      account_id: "11111111-1111-4111-8111-111111111111",
      amount_minor: 12_500,
      status: "active",
      created_at: "2026-11-30T10:00:00Z",
    },
  ],
  outbox: [
    {
      id: "55555555-5555-4555-8555-555555555555",
      aggregate_type: "payment",
      aggregate_id: "44444444-4444-4444-8444-444444444444",
      event_type: "payment.reserved.v1",
      created_at: "2026-11-30T10:00:00Z",
    },
  ],
  payments: [],
};

const CLEAN_RECON: ReconciliationReport = {
  latest_run: {
    id: "66666666-6666-4666-8666-666666666666",
    started_at: "2026-11-30T10:00:00Z",
    completed_at: "2026-11-30T10:00:01Z",
    status: "clean",
    ledger_settled_count: 1,
    ledger_settled_minor: 25_000,
    bank_settled_count: 1,
    bank_settled_minor: 25_000,
    break_count: 0,
    invariants_ok: true,
    liquidity_available_minor: 37_500,
    liquidity_held_minor: 12_500,
    active_holds_count: 1,
  },
  breaks: [],
  liquidity: {
    customer_available_minor: 37_500,
    customer_held_minor: 12_500,
    settlement_net_minor: -50_000,
    active_holds_count: 1,
    active_holds_minor: 12_500,
    uncertain_payments_count: 0,
    invariants_ok: true,
    checked_at: "2026-11-30T10:00:01Z",
  },
  recent_runs: [],
};

const SAMPLE_ALERTS: FraudAlert[] = [
  {
    id: "77777777-7777-4777-8777-777777777777",
    event_id: "88888888-8888-4888-8888-888888888888",
    payment_id: "44444444-4444-4444-8444-444444444444",
    debtor_account_id: "11111111-1111-4111-8111-111111111111",
    creditor_iban: "DE89370400440532013000",
    rule_code: "HIGH_VALUE_TRANSFER",
    severity: "high",
    amount_minor: 750_000,
    window_count: 1,
    window_sum_minor: 750_000,
    created_at: "2026-11-30T10:00:01Z",
  },
  {
    id: "99999999-9999-4999-8999-999999999999",
    event_id: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
    payment_id: "44444444-4444-4444-8444-444444444444",
    debtor_account_id: "11111111-1111-4111-8111-111111111111",
    creditor_iban: "DE89370400440532013000",
    rule_code: "VELOCITY_COUNT",
    severity: "medium",
    amount_minor: 20_000,
    window_count: 6,
    window_sum_minor: 120_000,
    created_at: "2026-11-30T10:00:02Z",
  },
];

describe("LedgerAuditPanel", () => {
  it("renders populated double-entry ledger, handles empty state, invariant drift, and errors", async () => {
    const user = userEvent.setup();
    server.use(http.get("*/api/audit/ledger", () => HttpResponse.json(POPULATED_AUDIT)));

    render(<LedgerAuditPanel active={true} />);
    expect(await screen.findByText(/Invariants OK \(Zero-Sum\)/)).toBeInTheDocument();
    expect(screen.getByText("María García López")).toBeInTheDocument();
    expect(screen.getByText("hold:pay-1")).toBeInTheDocument();
    expect(screen.getByText("payment.reserved.v1")).toBeInTheDocument();

    // Empty + drift state displays every non-zero invariant counter
    server.use(
      http.get("*/api/audit/ledger", () =>
        HttpResponse.json({
          ...POPULATED_AUDIT,
          invariants: {
            ok: false,
            total_postings_sum: 100,
            unbalanced_journals: 1,
            mismatched_account_heads: 2,
            negative_accounts: 1,
            mismatched_active_holds: 1,
          },
          accounts: [],
          postings: [],
          outbox: [],
        }),
      ),
    );
    await user.click(screen.getByRole("button", { name: "Refresh ledger" }));
    expect(await screen.findByText(/Invariant Drift Detected/)).toBeInTheDocument();
    expect(screen.getByRole("alert")).toHaveTextContent(/unbalanced journals: 1/);
    expect(screen.getByRole("alert")).toHaveTextContent(/mismatched account_heads: 2/);
    expect(screen.getByText("No ledger accounts provisioned yet.")).toBeInTheDocument();

    // HTTP & network errors
    server.use(
      http.get("*/api/audit/ledger", () => HttpResponse.json({ detail: "db down" }, { status: 502 })),
    );
    await user.click(screen.getByRole("button", { name: "Refresh ledger" }));
    expect(await screen.findByText("db down")).toBeInTheDocument();

    server.use(http.get("*/api/audit/ledger", () => HttpResponse.error()));
    await user.click(screen.getByRole("button", { name: "Refresh ledger" }));
    expect(await screen.findByText(/Could not reach payments-api/)).toBeInTheDocument();
  });
});

describe("FraudAndReconPanel", () => {
  it("loads reconciliation + fraud alerts, triggers reconciliation run, and renders breaks", async () => {
    const user = userEvent.setup();
    server.use(
      http.get("*/api/reconciliation/report", () => HttpResponse.json(CLEAN_RECON)),
      http.get("*/api/fraud/alerts", () => HttpResponse.json({ alerts: [] })),
      http.post("*/api/reconciliation/run", () =>
        HttpResponse.json({
          ...CLEAN_RECON,
          breaks: [
            {
              id: "b1",
              run_id: "r1",
              uetr: "u1",
              end_to_end_id: "E2E-DRIFT-1",
              break_type: "missing_in_bank",
              ledger_amount_minor: 5000,
              created_at: "2026-11-30T10:00:05Z",
            },
            {
              id: "b2",
              run_id: "r1",
              uetr: "u2",
              end_to_end_id: "E2E-DRIFT-2",
              break_type: "missing_in_ledger",
              bank_amount_minor: 7500,
              created_at: "2026-11-30T10:00:05Z",
            },
          ],
        }),
      ),
    );

    render(<FraudAndReconPanel active={true} />);
    expect(await screen.findByText(/Clean · 0 breaks/)).toBeInTheDocument();
    expect(screen.getByText(/No fraud velocity alerts triggered/)).toBeInTheDocument();

    // Run reconciliation -> displays breaks table
    await user.click(screen.getByRole("button", { name: "Run Reconciliation Now" }));
    expect(await screen.findByText("2 break(s)")).toBeInTheDocument();
    expect(screen.getByText("E2E-DRIFT-1")).toBeInTheDocument();
    expect(screen.getByText("E2E-DRIFT-2")).toBeInTheDocument();

    // Refresh with fraud alerts populated + failed/pending/drift reconciliation statuses
    server.use(http.get("*/api/fraud/alerts", () => HttpResponse.json({ alerts: SAMPLE_ALERTS })));
    await user.click(screen.getByRole("button", { name: "Refresh alerts" }));
    expect(await screen.findByText("HIGH_VALUE_TRANSFER")).toBeInTheDocument();
    expect(screen.getByText("VELOCITY_COUNT")).toBeInTheDocument();

    server.use(
      http.get("*/api/reconciliation/report", () =>
        HttpResponse.json({ ...CLEAN_RECON, latest_run: null }),
      ),
    );
    await user.click(screen.getByRole("button", { name: "Refresh alerts" }));
    expect(await screen.findByText("Pending first run")).toBeInTheDocument();

    server.use(
      http.get("*/api/reconciliation/report", () =>
        HttpResponse.json({
          ...CLEAN_RECON,
          latest_run: { ...CLEAN_RECON.latest_run!, status: "failed", error_message: "camt.053 502" },
        }),
      ),
    );
    await user.click(screen.getByRole("button", { name: "Refresh alerts" }));
    expect(await screen.findByText("Last run failed")).toBeInTheDocument();
    expect(screen.getByText(/camt\.053 502/)).toBeInTheDocument();

    server.use(
      http.get("*/api/reconciliation/report", () =>
        HttpResponse.json({
          ...CLEAN_RECON,
          liquidity: { ...CLEAN_RECON.liquidity, invariants_ok: false },
        }),
      ),
    );
    await user.click(screen.getByRole("button", { name: "Refresh alerts" }));
    expect(await screen.findByText("Invariant Drift Detected")).toBeInTheDocument();
  });

  it("handles reconciliation and fraud API HTTP + network failures independently", async () => {
    const user = userEvent.setup();
    server.use(
      http.get("*/api/reconciliation/report", () =>
        HttpResponse.json({ detail: "recon unavailable" }, { status: 502 }),
      ),
      http.get("*/api/fraud/alerts", () =>
        HttpResponse.json({ detail: "fraud unavailable" }, { status: 502 }),
      ),
      http.post("*/api/reconciliation/run", () =>
        HttpResponse.json({ detail: "camt053 timeout" }, { status: 504 }),
      ),
    );

    render(<FraudAndReconPanel active={true} />);
    const alerts = await screen.findAllByRole("alert");
    expect(alerts.map((el) => el.textContent).join(" ")).toContain("recon unavailable");
    expect(alerts.map((el) => el.textContent).join(" ")).toContain("fraud unavailable");

    await user.click(screen.getByRole("button", { name: "Run Reconciliation Now" }));
    expect(await screen.findByText("camt053 timeout")).toBeInTheDocument();

    server.use(
      http.get("*/api/reconciliation/report", () => HttpResponse.error()),
      http.get("*/api/fraud/alerts", () => HttpResponse.error()),
      http.post("*/api/reconciliation/run", () => HttpResponse.error()),
    );
    await user.click(screen.getByRole("button", { name: "Refresh alerts" }));
    expect(await screen.findByText(/Could not reach reconciliation service/)).toBeInTheDocument();
    expect(await screen.findByText(/Could not reach fraud alerts endpoint/)).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Run Reconciliation Now" }));
    expect(await screen.findByText(/Could not reach reconciliation service to run check/)).toBeInTheDocument();
  });
});
