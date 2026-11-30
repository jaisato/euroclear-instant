import type { DemoScenario } from "@/lib/types";

/**
 * Default placeholder debtor account UUID matching typical local seed workflows.
 * Operators can replace it with any account created via POST /v1/accounts.
 */
export const DEFAULT_DEBTOR_ACCOUNT_ID = "11111111-1111-4111-8111-111111111111";

/**
 * Preloaded SEPA Instant scenarios aligned with the seeded European PSP
 * directory in services/vop/crates/vop-service/src/directory.rs.
 */
export const DEFAULT_SCENARIO: DemoScenario = {
  id: "vop-mtch-natural",
  label: "Exact Match (MTCH)",
  badge: "MTCH",
  summary: "Spanish natural person matching legal holder name exactly.",
  debtorAccountId: DEFAULT_DEBTOR_ACCOUNT_ID,
  creditorIban: "ES7921000813610123456789",
  creditorBic: "CAIXESBBXXX",
  creditorName: "María García López",
  partyType: "natural_person",
  amountEur: "250.00",
  remittanceInfo: "Invoice 2026-0418",
};

export const DEMO_SCENARIOS: readonly DemoScenario[] = [
  DEFAULT_SCENARIO,
  {
    id: "vop-cmtc-close",
    label: "Close Match (CMTC)",
    badge: "CMTC",
    summary: "Missing second surname triggers CMTC with EPC suggested legal name.",
    debtorAccountId: DEFAULT_DEBTOR_ACCOUNT_ID,
    creditorIban: "ES7921000813610123456789",
    creditorBic: "CAIXESBBXXX",
    creditorName: "Maria Garcia",
    partyType: "natural_person",
    amountEur: "125.50",
    remittanceInfo: "Consulting milestone Q4",
  },
  {
    id: "vop-mtch-legal",
    label: "Trading Name (Legal)",
    badge: "MTCH",
    summary: "Corporate trading name matched against registered legal entity.",
    debtorAccountId: DEFAULT_DEBTOR_ACCOUNT_ID,
    creditorIban: "ES9121000418450200051332",
    creditorBic: "CAIXESBBXXX",
    creditorName: "Inditex",
    partyType: "legal_entity",
    amountEur: "4500.00",
    remittanceInfo: "Supplier settlement PO-8821",
  },
  {
    id: "vop-nmtc-mismatch",
    label: "Name Mismatch (NMTC)",
    badge: "NMTC",
    summary: "Wrong beneficiary name on German IBAN triggers fraud liability gate.",
    debtorAccountId: DEFAULT_DEBTOR_ACCOUNT_ID,
    creditorIban: "DE89370400440532013000",
    creditorBic: "COBADEFFXXX",
    creditorName: "Max Mustermann",
    partyType: "natural_person",
    amountEur: "890.00",
    remittanceInfo: "Equipment deposit",
  },
  {
    id: "vop-noap-degraded",
    label: "PSP Degraded (NOAP)",
    badge: "NOAP",
    summary: "Unreachable responding PSP degrades cleanly to NOAP per ADR-0004.",
    debtorAccountId: DEFAULT_DEBTOR_ACCOUNT_ID,
    creditorIban: "DE44500105175407324931",
    creditorBic: "FAILDEFFXXX",
    creditorName: "Elena Navarro",
    partyType: "natural_person",
    amountEur: "150.00",
    remittanceInfo: "Cross-border test transfer",
  },
] as const;
