"use client";

import { useEffect, useRef, useState } from "react";
import { formatEurMinor, formatIban } from "@/lib/format";
import { parseJsonSafe } from "@/lib/http";
import type { FraudAlert, ProblemDetails, ReconciliationReport } from "@/lib/types";

type FraudAndReconPanelProps = {
  active: boolean;
};

function severityTone(severity: FraudAlert["severity"]): "warn" | "danger" {
  return severity === "critical" || severity === "high" ? "danger" : "warn";
}

type ReconStatusBadge = {
  tone: "ok" | "info" | "danger";
  symbol: string;
  label: string;
};

function getReconBadge(report: ReconciliationReport): ReconStatusBadge {
  if (!report.liquidity.invariants_ok) {
    return { tone: "danger", symbol: "✕", label: "Invariant Drift Detected" };
  }
  if (!report.latest_run) {
    return { tone: "info", symbol: "◌", label: "Pending first run" };
  }
  if (report.latest_run.status === "failed") {
    return { tone: "danger", symbol: "✕", label: "Last run failed" };
  }
  if (report.breaks.length > 0 || report.latest_run.status === "breaks_found") {
    return { tone: "danger", symbol: "!", label: `${report.breaks.length} break(s)` };
  }
  return { tone: "ok", symbol: "✓", label: "Clean · 0 breaks" };
}

export function FraudAndReconPanel({ active }: FraudAndReconPanelProps) {
  const [report, setReport] = useState<ReconciliationReport | null>(null);
  const [alerts, setAlerts] = useState<FraudAlert[]>([]);
  const [alertsLoaded, setAlertsLoaded] = useState(false);
  const [refreshTick, setRefreshTick] = useState(0);
  const [runningRecon, setRunningRecon] = useState(false);
  const [reconError, setReconError] = useState<string | null>(null);
  const [fraudError, setFraudError] = useState<string | null>(null);

  const reconSeqRef = useRef(0);
  const loadAbortRef = useRef<AbortController | null>(null);

  useEffect(() => {
    if (!active) {
      return;
    }
    const seq = ++reconSeqRef.current;
    const ac = new AbortController();
    loadAbortRef.current = ac;

    Promise.allSettled([
      fetch("/api/reconciliation/report", { cache: "no-store", signal: ac.signal }),
      fetch("/api/fraud/alerts?limit=50", { cache: "no-store", signal: ac.signal }),
    ]).then(async ([reconOutcome, fraudOutcome]) => {
      if (ac.signal.aborted) return;

      if (seq === reconSeqRef.current) {
        if (reconOutcome.status === "rejected") {
          setReconError("Could not reach reconciliation service.");
        } else {
          const reconData = await parseJsonSafe<ReconciliationReport & Partial<ProblemDetails>>(
            reconOutcome.value,
          );
          if (ac.signal.aborted || seq !== reconSeqRef.current) return;
          if (!reconOutcome.value.ok) {
            setReconError(
              reconData.detail ??
                `Failed to load reconciliation report (HTTP ${reconOutcome.value.status}).`,
            );
          } else {
            setReconError(null);
            setReport(reconData);
          }
        }
      }

      if (fraudOutcome.status === "rejected") {
        setFraudError("Could not reach fraud alerts endpoint.");
      } else {
        const fraudData = await parseJsonSafe<{ alerts?: FraudAlert[] } & Partial<ProblemDetails>>(
          fraudOutcome.value,
        );
        if (ac.signal.aborted) return;
        if (!fraudOutcome.value.ok) {
          setFraudError(
            fraudData.detail ?? `Failed to load fraud alerts (HTTP ${fraudOutcome.value.status}).`,
          );
        } else {
          setFraudError(null);
          setAlerts(fraudData.alerts ?? []);
          setAlertsLoaded(true);
        }
      }
    });

    return () => {
      ac.abort();
      if (loadAbortRef.current === ac) {
        loadAbortRef.current = null;
      }
    };
  }, [active, refreshTick]);

  async function handleRunReconciliation() {
    const seq = ++reconSeqRef.current;
    setRunningRecon(true);
    setReconError(null);
    try {
      const res = await fetch("/api/reconciliation/run", { method: "POST" });
      const data = await parseJsonSafe<ReconciliationReport & Partial<ProblemDetails>>(res);
      if (seq !== reconSeqRef.current) return;
      if (!res.ok) {
        setReconError(data.detail ?? `Reconciliation run failed (HTTP ${res.status}).`);
        return;
      }
      setReport(data);
    } catch {
      if (seq === reconSeqRef.current) {
        setReconError("Could not reach reconciliation service to run check.");
      }
    } finally {
      if (seq === reconSeqRef.current) {
        setRunningRecon(false);
      }
    }
  }

  const badge = report ? getReconBadge(report) : null;

  return (
    <div className="audit-stack">
      <section className="panel" aria-label="24/7 Reconciliation and liquidity">
        <div className="panel-header">
          <h2>24/7 Reconciliation &amp; Liquidity</h2>
          <div className="env-meta">
            {badge && (
              <span className={`pill pill--${badge.tone}`} role="status" aria-live="polite">
                <span aria-hidden="true">{badge.symbol}</span>
                <span>{badge.label}</span>
              </span>
            )}
            <button
              type="button"
              className="btn btn--primary btn--compact"
              disabled={runningRecon}
              onClick={() => void handleRunReconciliation()}
            >
              {runningRecon ? "Reconciling…" : "Run Reconciliation Now"}
            </button>
          </div>
        </div>

        {reconError && (
          <div className="alert alert--danger" role="alert">
            <p>{reconError}</p>
          </div>
        )}

        {report?.latest_run?.status === "failed" && report.latest_run.error_message && (
          <div className="alert alert--danger" role="alert">
            <p>
              <strong>Latest reconciliation run failed:</strong> {report.latest_run.error_message}
            </p>
          </div>
        )}

        {!report && !reconError && (
          <div className="empty-state" role="status">
            <p>Loading 24/7 liquidity &amp; reconciliation status…</p>
          </div>
        )}

        {report && (
          <>
            <div className="stat-grid" aria-label="24/7 liquidity metrics">
              <div className="stat-card">
                <span className="stat-label">Customer Available</span>
                <strong className="mono">
                  {formatEurMinor(report.liquidity.customer_available_minor)}
                </strong>
              </div>
              <div className="stat-card">
                <span className="stat-label">Customer Held</span>
                <strong className="mono">{formatEurMinor(report.liquidity.customer_held_minor)}</strong>
              </div>
              <div className="stat-card">
                <span className="stat-label">Settlement Net</span>
                <strong className="mono">
                  {formatEurMinor(report.liquidity.settlement_net_minor)}
                </strong>
              </div>
              <div className="stat-card">
                <span className="stat-label">Active Holds / Uncertain</span>
                <strong className="mono">
                  {report.liquidity.active_holds_count} / {report.liquidity.uncertain_payments_count}
                </strong>
              </div>
            </div>

            {report.breaks.length > 0 && (
              <>
                <h3 id="recon-breaks-heading" className="section-subheading">
                  Reconciliation Breaks
                </h3>
                <div
                  className="table-wrap"
                  role="region"
                  aria-labelledby="recon-breaks-heading"
                  tabIndex={0}
                >
                  <table className="data-table">
                    <thead>
                      <tr>
                        <th scope="col">Break Type</th>
                        <th scope="col">EndToEndId / UETR</th>
                        <th scope="col">Ledger Amount</th>
                        <th scope="col">Bank Amount</th>
                      </tr>
                    </thead>
                    <tbody>
                      {report.breaks.map((b) => (
                        <tr key={b.id}>
                          <td className="mono">{b.break_type}</td>
                          <td className="mono">{b.end_to_end_id || b.uetr}</td>
                          <td className="mono">
                            {b.ledger_amount_minor != null
                              ? formatEurMinor(b.ledger_amount_minor)
                              : "—"}
                          </td>
                          <td className="mono">
                            {b.bank_amount_minor != null ? formatEurMinor(b.bank_amount_minor) : "—"}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              </>
            )}
          </>
        )}
      </section>

      <section className="panel" aria-label="Real-time fraud alerts">
        <div className="panel-header">
          <h2 id="fraud-alerts-heading">Fraud Velocity Alerts</h2>
          <button
            type="button"
            className="btn btn--secondary btn--compact"
            onClick={() => setRefreshTick((n) => n + 1)}
          >
            Refresh alerts
          </button>
        </div>

        {fraudError && (
          <div className="alert alert--danger" role="alert">
            <p>{fraudError}</p>
          </div>
        )}

        {!alertsLoaded && !fraudError && (
          <div className="empty-state" role="status">
            <p>Loading fraud velocity alerts…</p>
          </div>
        )}

        {alertsLoaded && alerts.length === 0 && !fraudError && (
          <div className="empty-state" role="status">
            <p>No fraud velocity alerts triggered.</p>
            <p className="muted">
              Sliding-window Redis Lua detector monitors payments.events.v1 for burst count,
              cumulative window amount, and high-value transfers (&ge; €5,000.00).
            </p>
          </div>
        )}

        {alerts.length > 0 && (
          <div
            className="table-wrap"
            role="region"
            aria-labelledby="fraud-alerts-heading"
            tabIndex={0}
          >
            <table className="data-table">
              <thead>
                <tr>
                  <th scope="col">Severity</th>
                  <th scope="col">Rule</th>
                  <th scope="col">Creditor IBAN</th>
                  <th scope="col">Amount</th>
                  <th scope="col">Window</th>
                </tr>
              </thead>
              <tbody>
                {alerts.map((a) => (
                  <tr key={a.id}>
                    <td>
                      <span className={`pill pill--${severityTone(a.severity)}`}>
                        <span aria-hidden="true">!</span>
                        <span>{a.severity.toUpperCase()}</span>
                      </span>
                    </td>
                    <td className="mono">{a.rule_code}</td>
                    <td className="mono">{formatIban(a.creditor_iban)}</td>
                    <td className="mono">{formatEurMinor(a.amount_minor)}</td>
                    <td className="mono">
                      {a.window_count} tx · {formatEurMinor(a.window_sum_minor)}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>
    </div>
  );
}
