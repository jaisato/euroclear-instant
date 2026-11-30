export type PartyType = "natural_person" | "legal_entity";

export type VopOutcome = "MTCH" | "CMTC" | "NMTC" | "NOAP";

export type PaymentStatus = "reserved" | "uncertain" | "settled" | "reverted";

export type VopRequest = {
  iban: string;
  party_name: string;
  party_type: PartyType;
  bic?: string;
};

export type VopResponse = {
  outcome: VopOutcome;
  suggested_name?: string;
  reason_code: string;
  requires_acknowledgement: boolean;
  degraded: boolean;
  circuit_state?: string;
  score?: number;
  latency_us: number;
  rules_version?: string;
};

export type CreatePaymentRequest = {
  debtor_account_id: string;
  creditor_iban: string;
  creditor_bic: string;
  creditor_name: string;
  amount_minor: number;
  currency: "EUR";
  end_to_end_id: string;
  remittance_info?: string;
};

export type Payment = {
  id: string;
  end_to_end_id: string;
  uetr: string;
  debtor_account_id: string;
  creditor_iban: string;
  creditor_bic: string;
  creditor_name: string;
  amount_minor: number;
  currency: string;
  remittance_info?: string;
  status: PaymentStatus;
  hold_id: string;
  created_at: string;
  updated_at: string;
};

export type ProblemDetails = {
  type: string;
  title: string;
  status: number;
  code: string;
  detail?: string;
};

export type TimelineEntry = {
  id: string;
  status: PaymentStatus;
  timestamp: string;
  note: string;
};

export type DemoScenario = {
  id: string;
  label: string;
  badge: VopOutcome;
  summary: string;
  debtorAccountId: string;
  creditorIban: string;
  creditorBic: string;
  creditorName: string;
  partyType: PartyType;
  amountEur: string;
  remittanceInfo: string;
};

export type FaultMode =
  | "accept"
  | "reject"
  | "delay"
  | "timeout_12s"
  | "drop"
  | "duplicate_ack"
  | "partition";

export type FaultRule = {
  mode: FaultMode;
  latency_ms?: number;
  reject_code?: string;
  failure_rate?: number;
};

export type FaultPolicy = FaultRule & {
  seed?: number;
  by_bic?: Record<string, FaultRule>;
};

export type AuditAccount = {
  id: string;
  iban: string;
  bic: string;
  holder_name: string;
  kind: "customer" | "settlement" | "suspense";
  available_minor: number;
  held_minor: number;
  last_seq: number;
  updated_at: string;
};

export type AuditPosting = {
  id: number;
  journal_id: string;
  reference: string;
  description: string;
  account_id: string;
  account_seq: number;
  amount_minor: number;
  bucket: "available" | "held";
  created_at: string;
};

export type AuditHold = {
  id: string;
  payment_id: string;
  account_id: string;
  amount_minor: number;
  status: "active" | "settled" | "released";
  created_at: string;
  resolved_at?: string;
};

export type AuditOutboxEvent = {
  id: string;
  aggregate_type: string;
  aggregate_id: string;
  event_type: string;
  trace_parent?: string;
  created_at: string;
};

export type AuditInvariants = {
  ok: boolean;
  total_postings_sum: number;
  unbalanced_journals: number;
  mismatched_account_heads: number;
  negative_accounts: number;
  mismatched_active_holds: number;
};

export type LedgerAuditView = {
  checked_at: string;
  invariants: AuditInvariants;
  accounts: AuditAccount[];
  postings: AuditPosting[];
  holds: AuditHold[];
  outbox: AuditOutboxEvent[];
  payments: Payment[];
};

export type FraudAlert = {
  id: string;
  event_id: string;
  payment_id: string;
  debtor_account_id: string;
  creditor_iban: string;
  rule_code: string;
  severity: "medium" | "high" | "critical";
  amount_minor: number;
  window_count: number;
  window_sum_minor: number;
  trace_parent?: string;
  details?: Record<string, unknown>;
  created_at: string;
};

export type LiquidityPosition = {
  customer_available_minor: number;
  customer_held_minor: number;
  settlement_net_minor: number;
  active_holds_count: number;
  active_holds_minor: number;
  uncertain_payments_count: number;
  invariants_ok: boolean;
  checked_at: string;
};

export type ReconciliationRun = {
  id: string;
  started_at: string;
  completed_at: string;
  status: "clean" | "breaks_found" | "failed";
  ledger_settled_count: number;
  ledger_settled_minor: number;
  bank_settled_count: number;
  bank_settled_minor: number;
  break_count: number;
  invariants_ok: boolean;
  liquidity_available_minor: number;
  liquidity_held_minor: number;
  active_holds_count: number;
  error_message?: string;
};

export type ReconciliationBreak = {
  id: string;
  run_id: string;
  uetr: string;
  end_to_end_id: string;
  break_type: string;
  ledger_amount_minor?: number;
  bank_amount_minor?: number;
  ledger_status?: string;
  details?: Record<string, unknown>;
  created_at: string;
};

export type ReconciliationReport = {
  latest_run: ReconciliationRun | null;
  breaks: ReconciliationBreak[];
  liquidity: LiquidityPosition;
  recent_runs: ReconciliationRun[];
};

export function isTerminalPaymentStatus(status: PaymentStatus): boolean {
  return status === "settled" || status === "reverted";
}
