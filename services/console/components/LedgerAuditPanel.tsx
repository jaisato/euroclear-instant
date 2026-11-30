"use client";

import { useEffect, useState } from "react";
import { formatEurMinor, formatIban } from "@/lib/format";
import { parseJsonSafe } from "@/lib/http";
import type { AuditInvariants, LedgerAuditView, ProblemDetails } from "@/lib/types";

type LedgerAuditPanelProps = {
  active: boolean;
};

function invariantDriftDetails(inv: AuditInvariants): string[] {
  const issues: string[] = [];
  if (inv.total_postings_sum !== 0) {
    issues.push(`sum(postings) = ${formatEurMinor(inv.total_postings_sum)}`);
  }
  if (inv.unbalanced_journals > 0) {
    issues.push(`unbalanced journals: ${inv.unbalanced_journals}`);
  }
  if (inv.mismatched_account_heads > 0) {
    issues.push(`mismatched account_heads: ${inv.mismatched_account_heads}`);
  }
  if (inv.negative_accounts > 0) {
    issues.push(`negative non-overdraft accounts: ${inv.negative_accounts}`);
  }
  if (inv.mismatched_active_holds > 0) {
    issues.push(`mismatched active holds: ${inv.mismatched_active_holds}`);
  }
  return issues;
}

export function LedgerAuditPanel({ active }: LedgerAuditPanelProps) {
  const [audit, setAudit] = useState<LedgerAuditView | null>(null);
  const [refreshTick, setRefreshTick] = useState(0);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!active) {
      return;
    }
    const ac = new AbortController();
    fetch("/api/audit/ledger?limit=25", { cache: "no-store", signal: ac.signal })
      .then(async (res) => {
        const data = await parseJsonSafe<LedgerAuditView & Partial<ProblemDetails>>(res);
        if (ac.signal.aborted) return;
        if (!res.ok) {
          setError(data.detail ?? `Failed to load ledger audit (HTTP ${res.status}).`);
          return;
        }
        setError(null);
        setAudit(data);
      })
      .catch(() => {
        if (!ac.signal.aborted) {
          setError("Could not reach payments-api ledger audit endpoint.");
        }
      });
    return () => ac.abort();
  }, [active, refreshTick]);

  const driftIssues = audit && !audit.invariants.ok ? invariantDriftDetails(audit.invariants) : [];

  return (
    <section className="panel" aria-label="Double-entry ledger audit viewer">
      <div className="panel-header">
        <h2>Double-Entry Ledger Audit</h2>
        <div className="env-meta">
          {audit && (
            <span
              className={`pill ${audit.invariants.ok ? "pill--ok" : "pill--danger"}`}
              role="status"
              aria-live="polite"
            >
              <span aria-hidden="true">{audit.invariants.ok ? "✓" : "✕"}</span>
              <span>
                {audit.invariants.ok ? "Invariants OK (Zero-Sum)" : "Invariant Drift Detected"}
              </span>
            </span>
          )}
          <button
            type="button"
            className="btn btn--secondary btn--compact"
            onClick={() => setRefreshTick((n) => n + 1)}
          >
            Refresh ledger
          </button>
        </div>
      </div>

      {error && (
        <div className="alert alert--danger" role="alert">
          <p>{error}</p>
        </div>
      )}

      {driftIssues.length > 0 && (
        <div className="alert alert--danger" role="alert">
          <p>
            <strong>Accounting invariant failure:</strong> {driftIssues.join(" · ")}
          </p>
        </div>
      )}

      {!audit && !error && (
        <div className="empty-state" role="status">
          <p>Loading repeatable-read ledger snapshot…</p>
        </div>
      )}

      {audit && (
        <>
          <div className="stat-grid" aria-label="Ledger invariant metrics">
            <div className="stat-card">
              <span className="stat-label">Sum(postings)</span>
              <strong className="mono">{formatEurMinor(audit.invariants.total_postings_sum)}</strong>
            </div>
            <div className="stat-card">
              <span className="stat-label">Accounts</span>
              <strong className="mono">{audit.accounts.length}</strong>
            </div>
            <div className="stat-card">
              <span className="stat-label">Recent Postings</span>
              <strong className="mono">{audit.postings.length}</strong>
            </div>
            <div className="stat-card">
              <span className="stat-label">Holds / Outbox</span>
              <strong className="mono">
                {audit.holds.length} / {audit.outbox.length}
              </strong>
            </div>
          </div>

          <h3 id="ledger-accounts-heading" className="section-subheading">
            Accounts &amp; Verifiable Heads
          </h3>
          {audit.accounts.length === 0 ? (
            <p className="muted">No ledger accounts provisioned yet.</p>
          ) : (
            <div
              className="table-wrap"
              role="region"
              aria-labelledby="ledger-accounts-heading"
              tabIndex={0}
            >
              <table className="data-table">
                <thead>
                  <tr>
                    <th scope="col">IBAN</th>
                    <th scope="col">Holder</th>
                    <th scope="col">Kind</th>
                    <th scope="col">Available</th>
                    <th scope="col">Held</th>
                    <th scope="col">Seq</th>
                  </tr>
                </thead>
                <tbody>
                  {audit.accounts.map((acc) => (
                    <tr key={acc.id}>
                      <td className="mono">{formatIban(acc.iban)}</td>
                      <td>{acc.holder_name}</td>
                      <td className="mono">{acc.kind}</td>
                      <td className="mono">{formatEurMinor(acc.available_minor)}</td>
                      <td className="mono">{formatEurMinor(acc.held_minor)}</td>
                      <td className="mono">{acc.last_seq}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}

          <h3 id="ledger-postings-heading" className="section-subheading">
            Immutable Double-Entry Postings
          </h3>
          {audit.postings.length === 0 ? (
            <p className="muted">No ledger postings recorded yet.</p>
          ) : (
            <div
              className="table-wrap"
              role="region"
              aria-labelledby="ledger-postings-heading"
              tabIndex={0}
            >
              <table className="data-table">
                <thead>
                  <tr>
                    <th scope="col">Journal Ref</th>
                    <th scope="col">Bucket</th>
                    <th scope="col">Signed Amount</th>
                    <th scope="col">Seq</th>
                    <th scope="col">Description</th>
                  </tr>
                </thead>
                <tbody>
                  {audit.postings.map((p) => (
                    <tr key={p.id}>
                      <td className="mono">{p.reference}</td>
                      <td className="mono">{p.bucket}</td>
                      <td className="mono">{formatEurMinor(p.amount_minor)}</td>
                      <td className="mono">{p.account_seq}</td>
                      <td>{p.description}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}

          <h3 id="ledger-outbox-heading" className="section-subheading">
            Transactional Outbox (CDC Feed)
          </h3>
          {audit.outbox.length === 0 ? (
            <p className="muted">No outbox events recorded yet.</p>
          ) : (
            <div
              className="table-wrap"
              role="region"
              aria-labelledby="ledger-outbox-heading"
              tabIndex={0}
            >
              <table className="data-table">
                <thead>
                  <tr>
                    <th scope="col">Event Type</th>
                    <th scope="col">Aggregate</th>
                    <th scope="col">Aggregate ID</th>
                    <th scope="col">Timestamp</th>
                  </tr>
                </thead>
                <tbody>
                  {audit.outbox.map((ev) => (
                    <tr key={ev.id}>
                      <td className="mono">{ev.event_type}</td>
                      <td className="mono">{ev.aggregate_type}</td>
                      <td className="mono">{ev.aggregate_id}</td>
                      <td className="mono">{ev.created_at}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </>
      )}
    </section>
  );
}
