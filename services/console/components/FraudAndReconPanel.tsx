"use client";

import { useEffect, useState } from "react";
import { formatEurMinor, formatIban } from "@/lib/format";
import { parseJsonSafe } from "@/lib/http";
import type { FraudAlert, ProblemDetails, ReconciliationReport } from "@/lib/types";

type FraudAndReconPanelProps = {
  active: boolean;
};

function severityTone(severity: FraudAlert["severity"]): "warn" | "danger" {
  return severity === "critical" || severity === "high" ? "danger" : "warn";
}

export function FraudAndReconPanel({ active }: FraudAndReconPanelProps) {
  const [report, setReport] = useState<ReconciliationReport | null>(null);
  const [alerts, setAlerts] = useState<FraudAlert[]>([]);
  const [refreshTick, setRefreshTick] = useState(0);
  const [runningRecon, setRunningRecon] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!active) {
      return;
    }
    const ac = new AbortController();
    Promise.all([
      fetch("/api/reconciliation/report", { cache: "no-store", signal: ac.signal }),
      fetch("/api/fraud/alerts?limit=50", { cache: "no-store", signal: ac.signal }),
    ])
      .then(async ([reconRes, fraudRes]) => {
        const reconData = await parseJsonSafe<ReconciliationReport & Partial<ProblemDetails>>(
          reconRes,
        );
        const fraudData = await parseJsonSafe<{ alerts?: FraudAlert[] } & Partial<ProblemDetails>>(
          fraudRes,
        );
        if (ac.signal.aborted) return;

        let nextErr: string | null = null;
        if (!reconRes.ok) {
          nextErr =
            reconData.detail ?? `Failed to load reconciliation report (HTTP ${reconRes.status}).`;
        } else {
          setReport(reconData);
        }
        if (!fraudRes.ok) {
          nextErr =
            nextErr ?? fraudData.detail ?? `Failed to load fraud alerts (HTTP ${fraudRes.status}).`;
        } else {
          setAlerts(fraudData.alerts ?? []);
        }
        setError(nextErr);
      })
      .catch(() => {
        if (!ac.signal.aborted) {
          setError("Could not reach reconciliation or fraud audit services.");
        }
      });
    return () => ac.abort();
  }, [active, refreshTick]);

  async function handleRunReconciliation() {
    setRunningRecon(true);
    setError(null);
    try {
      const res = await fetch("/api/reconciliation/run", { method: "POST" });
      const data = await parseJsonSafe<ReconciliationReport & Partial<ProblemDetails>>(res);
      if (!res.ok) {
        setError(data.detail ?? `Reconciliation run failed (HTTP ${res.status}).`);
        return;
      }
      setReport(data);
    } catch {
      setError("Could not reach reconciliation service to run check.");
    } finally {
      setRunningRecon(false);
    }
  }

  const reconClean =
    report !== null && report.liquidity.invariants_ok && report.breaks.length === 0;

  return (
    <div className="audit-stack">
      <section className="panel" aria-label="24/7 Reconciliation and liquidity">
        <div className="panel-header">
          <h2>24/7 Reconciliation &amp; Liquidity</h2>
          <div className="env-meta">
            {report && (
              <span
                className={`pill ${reconClean ? "pill--ok" : "pill--danger"}`}
                role="status"
                aria-live="polite"
              >
                <span aria-hidden="true">{reconClean ? "✓" : "!"}</span>
                <span>
                  {reconClean
                    ? `Clean · ${report.breaks.length} breaks`
                    : `${report.breaks.length} break(s)`}
                </span>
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

        {error && (
          <div className="alert alert--danger" role="alert">
            <p>{error}</p>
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
                <h3 className="section-subheading">Reconciliation Breaks</h3>
                <div className="table-wrap">
                  <table className="data-table">
                    <thead>
                      <tr>
                        <th scope="col">Break Type</th>
                        <th scope="col">EndToEndId</th>
                        <th scope="col">Ledger Amount</th>
                        <th scope="col">Bank Amount</th>
                      </tr>
                    </thead>
                    <tbody>
                      {report.breaks.map((b) => (
                        <tr key={b.id}>
                          <td className="mono">{b.break_type}</td>
                          <td className="mono">{b.end_to_end_id}</td>
                          <td className="mono">
                            {b.ledger_amount_minor !== undefined
                              ? formatEurMinor(b.ledger_amount_minor)
                              : "—"}
                          </td>
                          <td className="mono">
                            {b.bank_amount_minor !== undefined
                              ? formatEurMinor(b.bank_amount_minor)
                              : "—"}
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
          <h2>Fraud Velocity Alerts</h2>
          <button
            type="button"
            className="btn btn--secondary btn--compact"
            onClick={() => setRefreshTick((n) => n + 1)}
          >
            Refresh alerts
          </button>
        </div>

        {alerts.length === 0 ? (
          <div className="empty-state" role="status">
            <p>No fraud velocity alerts triggered.</p>
            <p className="muted">
              Sliding-window Redis Lua detector monitors payments.events.v1 for burst count,
              cumulative window amount, and high-value transfers (&ge; €5,000.00).
            </p>
          </div>
        ) : (
          <div className="table-wrap">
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
