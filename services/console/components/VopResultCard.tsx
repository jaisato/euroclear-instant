"use client";

import { formatLatencyUs } from "@/lib/format";
import type { VopOutcome, VopResponse } from "@/lib/types";

type VopResultCardProps = {
  result: VopResponse;
  acknowledged: boolean;
  onAcknowledgeChange: (checked: boolean) => void;
  onApplySuggestedName: (suggestedName: string) => void;
};

type OutcomeMeta = {
  tone: "ok" | "warn" | "danger" | "info";
  symbol: string;
  label: string;
  explanation: string;
  ackLabel: string;
};

const OUTCOME_META: Record<VopOutcome, OutcomeMeta> = {
  MTCH: {
    tone: "ok",
    symbol: "✓",
    label: "Match",
    explanation:
      "The beneficiary name matches the account holder registered at the responding PSP.",
    ackLabel: "",
  },
  CMTC: {
    tone: "warn",
    symbol: "!",
    label: "Close Match",
    explanation:
      "The beneficiary name is close to the registered account holder. Review the suggested legal name before authorising.",
    ackLabel: "I verified the beneficiary identity and authorise this transfer despite Close Match.",
  },
  NMTC: {
    tone: "danger",
    symbol: "✕",
    label: "No Match",
    explanation:
      "The entered name does NOT match the account holder. Continuing may send funds to the wrong recipient with payer liability under EPC VoP rules.",
    ackLabel:
      "I understand the mismatch risk and accept payer liability to authorise this transfer.",
  },
  NOAP: {
    tone: "info",
    symbol: "◌",
    label: "Verification Not Possible",
    explanation:
      "Verification of Payee could not be completed (responding PSP unavailable or account not eligible). Continuing operates under degraded mode (ADR-0004).",
    ackLabel:
      "I understand Verification of Payee was not possible and still want to authorise this transfer.",
  },
};

export function VopResultCard({
  result,
  acknowledged,
  onAcknowledgeChange,
  onApplySuggestedName,
}: VopResultCardProps) {
  const meta = OUTCOME_META[result.outcome] ?? OUTCOME_META.NOAP;
  const isDanger = result.outcome === "NMTC";
  const needsAck = result.requires_acknowledgement || result.outcome !== "MTCH";

  return (
    <section className={`alert alert--${meta.tone}`} aria-label="Verification of Payee result">
      <div role={isDanger ? "alert" : "status"} aria-live={isDanger ? "assertive" : "polite"}>
        <div className="alert-header">
          <span className={`pill pill--${meta.tone}`}>
            <span aria-hidden="true">{meta.symbol}</span>
            <span>
              {result.outcome} — {meta.label}
            </span>
          </span>
          <span className="muted mono">
            {formatLatencyUs(result.latency_us)}
            {result.reason_code ? ` · ${result.reason_code}` : ""}
            {result.degraded ? " · degraded" : ""}
          </span>
        </div>

        <p>{meta.explanation}</p>
      </div>

      {result.outcome === "CMTC" && result.suggested_name && (
        <div className="actions-row">
          <p className="muted">
            Suggested legal holder: <strong>{result.suggested_name}</strong>
          </p>
          <button
            type="button"
            className="btn btn--secondary"
            onClick={() => onApplySuggestedName(result.suggested_name!)}
          >
            Use suggested name
          </button>
        </div>
      )}

      {needsAck && (
        <label className="checkbox-row" htmlFor="vop-ack-checkbox">
          <input
            id="vop-ack-checkbox"
            type="checkbox"
            checked={acknowledged}
            onChange={(e) => onAcknowledgeChange(e.target.checked)}
          />
          <span>{meta.ackLabel || OUTCOME_META.NOAP.ackLabel}</span>
        </label>
      )}
    </section>
  );
}
