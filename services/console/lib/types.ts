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

export function isTerminalPaymentStatus(status: PaymentStatus): boolean {
  return status === "settled" || status === "reverted";
}
