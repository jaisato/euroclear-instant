"use client";

import { formatEurMinor, formatIban } from "@/lib/format";
import {
  isTerminalPaymentStatus,
  type Payment,
  type PaymentStatus,
  type TimelineEntry,
} from "@/lib/types";
import type { StreamState } from "@/lib/use-payment-stream";

type PaymentLiveStatusProps = {
  payment: Payment | null;
  timeline: readonly TimelineEntry[];
  streamState: StreamState;
  streamError: string | null;
  elapsedMs: number;
  idempotentReplay: boolean;
  refreshing: boolean;
  onRefresh: () => void;
};

const SLA_BUDGET_MS = 10_000;

const STATUS_BADGE: Record<
  PaymentStatus,
  { tone: "ok" | "warn" | "danger" | "info"; symbol: string; label: string }
> = {
  reserved: { tone: "info", symbol: "●", label: "Reserved (Hold Active)" },
  uncertain: { tone: "warn", symbol: "!", label: "Uncertain (pacs.028 Inquiry)" },
  settled: { tone: "ok", symbol: "✓", label: "Settled" },
  reverted: { tone: "danger", symbol: "✕", label: "Reverted (Hold Released)" },
};

export function PaymentLiveStatus({
  payment,
  timeline,
  streamState,
  streamError,
  elapsedMs,
  idempotentReplay,
  refreshing,
  onRefresh,
}: PaymentLiveStatusProps) {
  if (!payment) {
    return (
      <section className="panel" aria-label="Live execution monitor">
        <div className="panel-header">
          <h2>Live Execution Monitor</h2>
          <span className="pill">SSE idle</span>
        </div>
        <div className="empty-state" role="status">
          <p>No active SEPA Instant transfer yet.</p>
          <p className="muted">
            Run Step 1 (Verification of Payee) and authorise a transfer to watch the 10-second SLA
            countdown and status transitions in real time.
          </p>
        </div>
      </section>
    );
  }

  const badge = STATUS_BADGE[payment.status];
  const progressPct = Math.min(100, Math.round((elapsedMs / SLA_BUDGET_MS) * 100));
  const terminal = isTerminalPaymentStatus(payment.status);
  const slaBreached = elapsedMs > SLA_BUDGET_MS;
  const elapsedSec = (elapsedMs / 1000).toFixed(1);
  const progressClass =
    payment.status === "settled" && !slaBreached
      ? "sla-progress sla-progress--settled"
      : payment.status === "reverted" || slaBreached
        ? "sla-progress sla-progress--reverted"
        : "sla-progress";

  return (
    <section className="panel" aria-label="Live execution monitor">
      <div className="panel-header">
        <h2>Live Execution Monitor</h2>
        <div className="env-meta">
          <span className={`pill pill--${badge.tone}`} role="status" aria-live="polite">
            <span aria-hidden="true">{badge.symbol}</span>
            <span>{badge.label}</span>
          </span>
          <button
            type="button"
            className="btn btn--secondary btn--compact"
            disabled={refreshing}
            onClick={onRefresh}
          >
            {refreshing ? "Refreshing…" : "Refresh status"}
          </button>
        </div>
      </div>

      {idempotentReplay && (
        <div className="alert alert--info" role="status">
          <strong>Idempotent replay:</strong> Returned the stored response for this Idempotency-Key.
        </div>
      )}

      <dl className="kv-grid">
        <div>
          <dt>Amount</dt>
          <dd className="mono">{formatEurMinor(payment.amount_minor)}</dd>
        </div>
        <div>
          <dt>Stream</dt>
          <dd className="mono">{streamState}</dd>
        </div>
        <div>
          <dt>Payment ID</dt>
          <dd className="mono">{payment.id}</dd>
        </div>
        <div>
          <dt>UETR</dt>
          <dd className="mono">{payment.uetr}</dd>
        </div>
        <div>
          <dt>EndToEndId</dt>
          <dd className="mono">{payment.end_to_end_id}</dd>
        </div>
        <div>
          <dt>Creditor IBAN</dt>
          <dd className="mono">{formatIban(payment.creditor_iban)}</dd>
        </div>
      </dl>

      <div className="sla-bar">
        <div className="alert-header">
          <span className="muted">SEPA Instant 10 s execution budget</span>
          <span className="mono muted">
            {elapsedSec}s / 10.0s {slaBreached ? "· SLA exceeded" : ""}
            {terminal ? " · final" : ""}
          </span>
        </div>
        <progress
          className={progressClass}
          max={100}
          value={progressPct}
          aria-label="SEPA Instant 10 second execution budget"
          aria-valuetext={`${elapsedSec} seconds of 10.0 second budget${slaBreached ? ", SLA exceeded" : ""}`}
        />
      </div>

      {streamError && (
        <div className="alert alert--warn" role="alert">
          <p>{streamError}</p>
        </div>
      )}

      <h3 className="section-subheading">Lifecycle Events</h3>
      <ol className="timeline" aria-label="Payment status events" aria-live="polite">
        {timeline.map((entry) => {
          const itemBadge = STATUS_BADGE[entry.status];
          return (
            <li key={entry.id} className="timeline-item">
              <span>
                <strong>
                  <span aria-hidden="true">{itemBadge.symbol}</span> {entry.status.toUpperCase()}
                </strong>{" "}
                — {entry.note}
              </span>
              <time className="mono muted" dateTime={entry.timestamp}>
                {entry.timestamp}
              </time>
            </li>
          );
        })}
      </ol>
    </section>
  );
}
