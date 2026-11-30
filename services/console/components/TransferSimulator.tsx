"use client";

import { useEffect, useRef, useState } from "react";
import { PaymentLiveStatus } from "@/components/PaymentLiveStatus";
import { VopResultCard } from "@/components/VopResultCard";
import { generateEndToEndId, generateIdempotencyKey, parseEurToMinor } from "@/lib/format";
import { parseJsonSafe } from "@/lib/http";
import { DEFAULT_DEBTOR_ACCOUNT_ID, DEFAULT_SCENARIO, DEMO_SCENARIOS } from "@/lib/presets";
import type { DemoScenario, PartyType, Payment, ProblemDetails, VopResponse } from "@/lib/types";
import { usePaymentStream } from "@/lib/use-payment-stream";

type FormState = {
  debtorAccountId: string;
  creditorIban: string;
  creditorBic: string;
  creditorName: string;
  partyType: PartyType;
  amountEur: string;
  endToEndId: string;
  remittanceInfo: string;
};

function initialForm(scenario: DemoScenario): FormState {
  return {
    debtorAccountId: scenario.debtorAccountId,
    creditorIban: scenario.creditorIban,
    creditorBic: scenario.creditorBic,
    creditorName: scenario.creditorName,
    partyType: scenario.partyType,
    amountEur: scenario.amountEur,
    endToEndId: generateEndToEndId(),
    remittanceInfo: scenario.remittanceInfo,
  };
}

function problemMessage(problem: Partial<ProblemDetails>, fallback: string): string {
  if (problem.code === "sanctions_blocked") {
    return "Blocked by EU sanctions pre-screening (403 sanctions_blocked). Transfer cannot proceed.";
  }
  if (problem.detail) {
    return `${problem.code ? `[${problem.code}] ` : ""}${problem.detail}`;
  }
  return fallback;
}

const PAYEE_FIELDS: ReadonlySet<keyof FormState> = new Set([
  "creditorIban",
  "creditorBic",
  "creditorName",
  "partyType",
]);

export function TransferSimulator() {
  const [selectedPresetId, setSelectedPresetId] = useState<string | null>(DEFAULT_SCENARIO.id);
  const [form, setForm] = useState<FormState>(() => initialForm(DEFAULT_SCENARIO));
  const [idempotencyKey, setIdempotencyKey] = useState<string>(() => generateIdempotencyKey());
  const [vopLoading, setVopLoading] = useState(false);
  const [vopResult, setVopResult] = useState<VopResponse | null>(null);
  const [vopAcknowledged, setVopAcknowledged] = useState(false);
  const [submitLoading, setSubmitLoading] = useState(false);
  const [errorBanner, setErrorBanner] = useState<string | null>(null);
  const [amountInvalid, setAmountInvalid] = useState(false);

  const vopAbortRef = useRef<AbortController | null>(null);
  const vopSeqRef = useRef(0);
  const live = usePaymentStream();

  function cancelInFlightVop() {
    vopSeqRef.current += 1;
    if (vopAbortRef.current) {
      vopAbortRef.current.abort();
      vopAbortRef.current = null;
    }
    setVopLoading(false);
  }

  useEffect(() => cancelInFlightVop, []);

  function updateField<K extends keyof FormState>(key: K, value: FormState[K]) {
    setSelectedPresetId(null);
    setForm((prev) => ({
      ...prev,
      [key]: value,
      ...(key !== "endToEndId" ? { endToEndId: generateEndToEndId() } : {}),
    }));
    setIdempotencyKey(generateIdempotencyKey());
    if (PAYEE_FIELDS.has(key)) {
      cancelInFlightVop();
      setVopResult(null);
      setVopAcknowledged(false);
    }
    if (key === "amountEur") {
      setAmountInvalid(false);
    }
    setErrorBanner(null);
  }

  function applyPreset(scenario: DemoScenario) {
    cancelInFlightVop();
    live.reset();
    setSelectedPresetId(scenario.id);
    setForm(initialForm(scenario));
    setIdempotencyKey(generateIdempotencyKey());
    setVopResult(null);
    setVopAcknowledged(false);
    setAmountInvalid(false);
    setErrorBanner(null);
  }

  async function handleVerifyPayee() {
    cancelInFlightVop();
    const seq = vopSeqRef.current;
    const ac = new AbortController();
    vopAbortRef.current = ac;

    setErrorBanner(null);
    setVopLoading(true);
    setVopAcknowledged(false);
    try {
      const res = await fetch("/api/vop", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        signal: ac.signal,
        body: JSON.stringify({
          iban: form.creditorIban,
          party_name: form.creditorName,
          party_type: form.partyType,
          bic: form.creditorBic,
        }),
      });
      const data = await parseJsonSafe<VopResponse & Partial<ProblemDetails>>(res);
      if (seq !== vopSeqRef.current) {
        return;
      }
      if (!res.ok) {
        setVopResult(null);
        setErrorBanner(problemMessage(data, `Verification of Payee failed (HTTP ${res.status})`));
        return;
      }
      setVopResult(data);
    } catch {
      if (seq !== vopSeqRef.current) {
        return;
      }
      setVopResult(null);
      setErrorBanner("Could not reach Verification of Payee service.");
    } finally {
      if (seq === vopSeqRef.current) {
        vopAbortRef.current = null;
        setVopLoading(false);
      }
    }
  }

  const requiresAck =
    vopResult !== null && (vopResult.requires_acknowledgement || vopResult.outcome !== "MTCH");
  const canAuthorise =
    vopResult !== null && (!requiresAck || vopAcknowledged) && !submitLoading && !vopLoading;

  async function handleSubmitTransfer(e: React.FormEvent<HTMLFormElement>) {
    e.preventDefault();
    if (!canAuthorise) {
      return;
    }
    setErrorBanner(null);

    const amountMinor = parseEurToMinor(form.amountEur);
    if (amountMinor === null) {
      setAmountInvalid(true);
      setErrorBanner("Enter a valid EUR amount between €0.01 and €100,000.00.");
      return;
    }
    setAmountInvalid(false);

    setSubmitLoading(true);
    try {
      const res = await fetch("/api/payments", {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "Idempotency-Key": idempotencyKey,
        },
        body: JSON.stringify({
          debtor_account_id: form.debtorAccountId.trim(),
          creditor_iban: form.creditorIban.trim(),
          creditor_bic: form.creditorBic.trim(),
          creditor_name: form.creditorName.trim(),
          amount_minor: amountMinor,
          currency: "EUR",
          end_to_end_id: form.endToEndId.trim(),
          remittance_info: form.remittanceInfo.trim() || undefined,
        }),
      });
      const data = await parseJsonSafe<Payment & Partial<ProblemDetails>>(res);
      if (!res.ok) {
        setErrorBanner(problemMessage(data, `Transfer rejected (HTTP ${res.status})`));
        return;
      }
      live.trackPayment(data, res.headers.get("Idempotent-Replay") === "true");
    } catch {
      setErrorBanner("Could not reach payments API to submit transfer.");
    } finally {
      setSubmitLoading(false);
    }
  }

  return (
    <div className="workspace-grid">
      <section className="panel" aria-label="SEPA Instant transfer form">
        <div className="panel-header">
          <h2>SEPA Instant Transfer Simulator</h2>
          <span className="pill">EPC VoP · SCT Inst</span>
        </div>

        <div className="preset-strip" role="group" aria-label="Preloaded demo scenarios">
          {DEMO_SCENARIOS.map((scenario) => (
            <button
              key={scenario.id}
              type="button"
              className="preset-btn"
              aria-pressed={selectedPresetId === scenario.id}
              onClick={() => applyPreset(scenario)}
            >
              <span className="mono">{scenario.badge}</span>
              <span>{scenario.label}</span>
            </button>
          ))}
        </div>

        <form onSubmit={handleSubmitTransfer} noValidate>
          <div className="form-grid">
            <div className="field">
              <label htmlFor="debtor-account-id">Debtor Account UUID</label>
              <input
                id="debtor-account-id"
                className="mono"
                value={form.debtorAccountId}
                onChange={(e) => updateField("debtorAccountId", e.target.value)}
                placeholder={DEFAULT_DEBTOR_ACCOUNT_ID}
                required
              />
            </div>

            <div className="form-grid form-grid--two">
              <div className="field">
                <label htmlFor="creditor-iban">Creditor IBAN</label>
                <input
                  id="creditor-iban"
                  className="mono"
                  value={form.creditorIban}
                  onChange={(e) => updateField("creditorIban", e.target.value)}
                  required
                />
              </div>
              <div className="field">
                <label htmlFor="creditor-bic">Creditor BIC</label>
                <input
                  id="creditor-bic"
                  className="mono"
                  value={form.creditorBic}
                  onChange={(e) => updateField("creditorBic", e.target.value)}
                  required
                />
              </div>
            </div>

            <div className="form-grid form-grid--two">
              <div className="field">
                <label htmlFor="creditor-name">Beneficiary Name</label>
                <input
                  id="creditor-name"
                  value={form.creditorName}
                  onChange={(e) => updateField("creditorName", e.target.value)}
                  required
                />
              </div>
              <div className="field">
                <label htmlFor="party-type">Party Type</label>
                <select
                  id="party-type"
                  value={form.partyType}
                  onChange={(e) => updateField("partyType", e.target.value as PartyType)}
                >
                  <option value="natural_person">Natural person</option>
                  <option value="legal_entity">Legal entity</option>
                </select>
              </div>
            </div>

            <div className="form-grid form-grid--two">
              <div className="field">
                <label htmlFor="amount-eur">Amount (EUR)</label>
                <input
                  id="amount-eur"
                  className="mono"
                  inputMode="decimal"
                  aria-describedby="amount-eur-hint"
                  aria-invalid={amountInvalid}
                  value={form.amountEur}
                  onChange={(e) => updateField("amountEur", e.target.value)}
                  required
                />
                <span id="amount-eur-hint" className="field-hint">
                  Exact minor units (cents), max €100,000.00
                </span>
              </div>
              <div className="field">
                <label htmlFor="end-to-end-id">EndToEndId</label>
                <input
                  id="end-to-end-id"
                  className="mono"
                  value={form.endToEndId}
                  onChange={(e) => updateField("endToEndId", e.target.value)}
                  required
                />
              </div>
            </div>

            <div className="field">
              <label htmlFor="remittance-info">Remittance Information (optional)</label>
              <input
                id="remittance-info"
                value={form.remittanceInfo}
                onChange={(e) => updateField("remittanceInfo", e.target.value)}
                maxLength={140}
              />
            </div>
          </div>

          <div className="actions-row">
            <button
              type="button"
              className="btn btn--secondary"
              disabled={vopLoading || submitLoading}
              onClick={handleVerifyPayee}
            >
              {vopLoading ? "Verifying payee…" : "1. Verify Payee (VoP)"}
            </button>
            <button type="submit" className="btn btn--primary" disabled={!canAuthorise}>
              {submitLoading ? "Authorising…" : "2. Authorise & Send Instant Transfer"}
            </button>
            <button
              type="button"
              className="btn btn--secondary"
              onClick={() => {
                setForm((prev) => ({ ...prev, endToEndId: generateEndToEndId() }));
                setIdempotencyKey(generateIdempotencyKey());
              }}
            >
              New E2E / Idempotency Key
            </button>
          </div>
        </form>

        {vopResult && (
          <VopResultCard
            result={vopResult}
            acknowledged={vopAcknowledged}
            onAcknowledgeChange={setVopAcknowledged}
            onApplySuggestedName={(name) => updateField("creditorName", name)}
          />
        )}

        {errorBanner && (
          <div className="alert alert--danger" role="alert">
            <p>{errorBanner}</p>
          </div>
        )}
      </section>

      <PaymentLiveStatus
        payment={live.payment}
        timeline={live.timeline}
        streamState={live.streamState}
        streamError={live.streamError}
        elapsedMs={live.elapsedMs}
        idempotentReplay={live.idempotentReplay}
        refreshing={live.refreshing}
        onRefresh={live.refreshPayment}
      />
    </div>
  );
}
