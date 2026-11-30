"use client";

import { useCallback, useEffect, useRef, useState } from "react";
import { parseJsonSafe } from "@/lib/http";
import type { FaultMode, FaultPolicy, ProblemDetails } from "@/lib/types";

type FaultPreset = {
  id: string;
  label: string;
  mode: FaultMode;
  latency_ms: number;
  reject_code: string;
  failure_rate: number;
};

const FAULT_PRESETS: readonly FaultPreset[] = [
  { id: "healthy", label: "Healthy (accept)", mode: "accept", latency_ms: 0, reject_code: "AC04", failure_rate: 0 },
  { id: "timeout-12s", label: "12s Timeout (pacs.004)", mode: "timeout_12s", latency_ms: 12_000, reject_code: "AC04", failure_rate: 1 },
  { id: "drop", label: "Post-Commit Drop (pacs.028)", mode: "drop", latency_ms: 0, reject_code: "AC04", failure_rate: 1 },
  { id: "partition", label: "Partition (NOOR)", mode: "partition", latency_ms: 0, reject_code: "AC04", failure_rate: 1 },
  { id: "reject-ac04", label: "Reject (AC04 Closed)", mode: "reject", latency_ms: 0, reject_code: "AC04", failure_rate: 1 },
  { id: "duplicate-ack", label: "Duplicate ACK", mode: "duplicate_ack", latency_ms: 0, reject_code: "AC04", failure_rate: 1 },
];

type WorkflowStage = {
  step: string;
  iso: string;
  outcome: string;
  tone: "ok" | "warn" | "danger" | "info";
};

function stagesForMode(mode: FaultMode): WorkflowStage[] {
  const base: WorkflowStage[] = [
    { step: "1. Pre-Authorisation", iso: "EPC VoP + Sanctions", outcome: "Verified", tone: "ok" },
    { step: "2. Liquidity Hold", iso: "Double-entry ledger", outcome: "Reserved", tone: "info" },
    { step: "3. Dispatch Credit", iso: "pacs.008.001.08", outcome: "Sent to PSP", tone: "info" },
  ];
  switch (mode) {
    case "accept":
    case "delay":
    case "duplicate_ack":
      return [
        ...base,
        {
          step: "4. PSP Response",
          iso: "pacs.002 ACCP",
          outcome: mode === "duplicate_ack" ? "Duplicate ACCP (deduped)" : "Accepted < 10 s",
          tone: "ok",
        },
        { step: "5. Finality", iso: "Settle Hold + Outbox", outcome: "Settled", tone: "ok" },
      ];
    case "reject":
      return [
        ...base,
        { step: "4. PSP Response", iso: "pacs.002 RJCT", outcome: "Rejected immediately", tone: "danger" },
        { step: "5. Compensation", iso: "Release Hold + Outbox", outcome: "Reverted", tone: "danger" },
      ];
    case "drop":
      return [
        ...base,
        { step: "4. ACK Lost -> Inquiry", iso: "pacs.028.001.05", outcome: "Uncertain -> ACCP confirmed", tone: "warn" },
        { step: "5. Finality", iso: "Settle Hold (no double debit)", outcome: "Settled", tone: "ok" },
      ];
    case "timeout_12s":
      return [
        ...base,
        { step: "4. 10 s SLA Timeout", iso: "pacs.028 + pacs.004", outcome: "Late / return requested", tone: "warn" },
        { step: "5. Compensation", iso: "Release Hold / camt.056", outcome: "Reverted or Reconciled", tone: "danger" },
      ];
    case "partition":
      return [
        ...base,
        { step: "4. Partition -> Inquiry", iso: "pacs.028 -> NOOR", outcome: "Not received at PSP", tone: "warn" },
        { step: "5. Compensation", iso: "Release Hold + Outbox", outcome: "Reverted safely", tone: "danger" },
      ];
  }
}

const STRICT_INT_RE = /^-?\d+$/;
const STRICT_NONNEG_INT_RE = /^\d+$/;
const STRICT_RATE_RE = /^(?:0(?:\.\d+)?|1(?:\.0+)?)$/;

function parseStrictSeed(raw: string): number | null {
  const trimmed = raw.trim();
  if (!STRICT_INT_RE.test(trimmed)) {
    return null;
  }
  const value = Number(trimmed);
  return Number.isSafeInteger(value) ? value : null;
}

type FaultInjectorPanelProps = {
  active: boolean;
};

export function FaultInjectorPanel({ active }: FaultInjectorPanelProps) {
  const [policy, setPolicy] = useState<FaultPolicy>({
    mode: "accept",
    latency_ms: 0,
    reject_code: "AC04",
    failure_rate: 0,
    seed: 42,
  });
  const [loaded, setLoaded] = useState(false);
  const [mode, setMode] = useState<FaultMode>("accept");
  const [latencyMs, setLatencyMs] = useState("0");
  const [rejectCode, setRejectCode] = useState("AC04");
  const [failureRate, setFailureRate] = useState("0");
  const [seed, setSeed] = useState("42");
  const [refreshTick, setRefreshTick] = useState(0);
  const [saving, setSaving] = useState(false);
  const [statusMessage, setStatusMessage] = useState<string | null>(null);
  const [errorMessage, setErrorMessage] = useState<string | null>(null);

  const reqSeqRef = useRef(0);
  const loadAbortRef = useRef<AbortController | null>(null);

  const syncFromPolicy = useCallback((next: FaultPolicy) => {
    setPolicy(next);
    setLoaded(true);
    setMode(next.mode);
    setLatencyMs(String(next.latency_ms ?? 0));
    setRejectCode(next.reject_code ?? "AC04");
    setFailureRate(String(next.failure_rate ?? 0));
    setSeed(String(next.seed ?? 42));
  }, []);

  useEffect(() => {
    if (!active) {
      return;
    }
    const seq = ++reqSeqRef.current;
    const ac = new AbortController();
    loadAbortRef.current = ac;

    fetch("/api/faults", { cache: "no-store", signal: ac.signal })
      .then(async (res) => {
        const data = await parseJsonSafe<FaultPolicy & Partial<ProblemDetails>>(res);
        if (ac.signal.aborted || seq !== reqSeqRef.current) return;
        if (!res.ok) {
          setErrorMessage(data.detail ?? `Failed to load fault policy (HTTP ${res.status}).`);
          return;
        }
        setErrorMessage(null);
        syncFromPolicy(data);
      })
      .catch(() => {
        if (!ac.signal.aborted && seq === reqSeqRef.current) {
          setErrorMessage("Could not reach bank-simulator fault control API.");
        }
      });

    return () => {
      ac.abort();
      if (loadAbortRef.current === ac) {
        loadAbortRef.current = null;
      }
    };
  }, [active, refreshTick, syncFromPolicy]);

  async function applyPolicy(nextPolicy: FaultPolicy, label?: string) {
    loadAbortRef.current?.abort();
    const seq = ++reqSeqRef.current;
    setSaving(true);
    setErrorMessage(null);
    setStatusMessage(null);
    try {
      const payload: FaultPolicy = {
        ...nextPolicy,
        ...(policy.by_bic && Object.keys(policy.by_bic).length > 0 ? { by_bic: policy.by_bic } : {}),
      };
      const res = await fetch("/api/faults", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      const data = await parseJsonSafe<FaultPolicy & Partial<ProblemDetails>>(res);
      if (seq !== reqSeqRef.current) return;
      if (!res.ok) {
        setErrorMessage(data.detail ?? `Failed to update fault policy (HTTP ${res.status}).`);
        return;
      }
      syncFromPolicy(data);
      setStatusMessage(label ? `Applied preset: ${label}` : `Active fault mode set to ${data.mode}.`);
    } catch {
      if (seq === reqSeqRef.current) {
        setErrorMessage("Could not reach bank-simulator to update fault policy.");
      }
    } finally {
      if (seq === reqSeqRef.current) {
        setSaving(false);
      }
    }
  }

  async function handleFormSubmit(e: React.FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const latencyTrim = latencyMs.trim();
    const rateTrim = failureRate.trim();
    const parsedLatency = STRICT_NONNEG_INT_RE.test(latencyTrim) ? Number(latencyTrim) : -1;
    const parsedRate = STRICT_RATE_RE.test(rateTrim) ? Number(rateTrim) : -1;
    const parsedSeed = parseStrictSeed(seed);

    if (!Number.isSafeInteger(parsedLatency) || parsedLatency < 0 || parsedLatency > 60_000) {
      setErrorMessage("Latency must be an integer between 0 and 60000 ms.");
      return;
    }
    if (parsedRate < 0 || parsedRate > 1) {
      setErrorMessage("Failure rate must be a number between 0 and 1.");
      return;
    }
    if (parsedSeed === null) {
      setErrorMessage("PRNG seed must be a valid integer.");
      return;
    }

    await applyPolicy({
      mode,
      latency_ms: parsedLatency,
      reject_code: rejectCode.trim().toUpperCase(),
      failure_rate: parsedRate,
      seed: parsedSeed,
    });
  }

  async function handleReset() {
    loadAbortRef.current?.abort();
    const seq = ++reqSeqRef.current;
    setSaving(true);
    setErrorMessage(null);
    setStatusMessage(null);
    try {
      const res = await fetch("/api/faults/reset", { method: "POST" });
      const data = await parseJsonSafe<FaultPolicy & Partial<ProblemDetails>>(res);
      if (seq !== reqSeqRef.current) return;
      if (!res.ok) {
        setErrorMessage(data.detail ?? `Reset failed (HTTP ${res.status}).`);
        return;
      }
      syncFromPolicy(data);
      setStatusMessage("Bank simulator reset to healthy accept-all policy and cleared transfer state.");
    } catch {
      if (seq === reqSeqRef.current) {
        setErrorMessage("Could not reach bank-simulator to reset policy.");
      }
    } finally {
      if (seq === reqSeqRef.current) {
        setSaving(false);
      }
    }
  }

  const activeTone = policy.mode === "accept" ? "ok" : policy.mode === "delay" ? "info" : "warn";
  const stages = stagesForMode(policy.mode);

  return (
    <div className="workspace-grid">
      <section className="panel" aria-label="Receiving bank fault injector">
        <div className="panel-header">
          <h2>Receiving Bank Fault Injector</h2>
          <div className="env-meta">
            <span className={`pill pill--${loaded ? activeTone : "info"}`} role="status" aria-live="polite">
              {loaded ? `Active: ${policy.mode}` : "Syncing policy…"}
            </span>
            <button
              type="button"
              className="btn btn--secondary btn--compact"
              disabled={saving}
              onClick={() => setRefreshTick((n) => n + 1)}
            >
              Refresh
            </button>
          </div>
        </div>

        <div className="preset-strip" role="group" aria-label="Fault injection presets">
          {FAULT_PRESETS.map((preset) => (
            <button
              key={preset.id}
              type="button"
              className="preset-btn"
              disabled={saving}
              aria-pressed={loaded && policy.mode === preset.mode}
              onClick={() => {
                const parsedSeed = parseStrictSeed(seed);
                void applyPolicy(
                  {
                    mode: preset.mode,
                    latency_ms: preset.latency_ms,
                    reject_code: preset.reject_code,
                    failure_rate: preset.failure_rate,
                    seed: parsedSeed ?? 42,
                  },
                  preset.label,
                );
              }}
            >
              {preset.label}
            </button>
          ))}
        </div>

        <form onSubmit={handleFormSubmit} noValidate>
          <div className="form-grid form-grid--two">
            <div className="field">
              <label htmlFor="fault-mode">Fault Mode</label>
              <select
                id="fault-mode"
                value={mode}
                onChange={(e) => setMode(e.target.value as FaultMode)}
              >
                <option value="accept">accept — Immediate ACCP</option>
                <option value="delay">delay — Artificial latency</option>
                <option value="timeout_12s">timeout_12s — Exceed 10 s SLA</option>
                <option value="drop">drop — Commit then drop ACK</option>
                <option value="partition">partition — Unreachable (NOOR)</option>
                <option value="reject">reject — Immediate RJCT</option>
                <option value="duplicate_ack">duplicate_ack — Duplicate ACCP</option>
              </select>
            </div>
            <div className="field">
              <label htmlFor="fault-latency-ms">Latency (ms)</label>
              <input
                id="fault-latency-ms"
                className="mono"
                inputMode="numeric"
                value={latencyMs}
                onChange={(e) => setLatencyMs(e.target.value)}
              />
            </div>
            <div className="field">
              <label htmlFor="fault-reject-code">ISO Reject Code</label>
              <input
                id="fault-reject-code"
                className="mono"
                maxLength={4}
                value={rejectCode}
                onChange={(e) => setRejectCode(e.target.value)}
              />
            </div>
            <div className="field">
              <label htmlFor="fault-failure-rate">Failure Rate (0..1)</label>
              <input
                id="fault-failure-rate"
                className="mono"
                inputMode="decimal"
                value={failureRate}
                onChange={(e) => setFailureRate(e.target.value)}
              />
            </div>
            <div className="field">
              <label htmlFor="fault-seed">PRNG Seed</label>
              <input
                id="fault-seed"
                className="mono"
                inputMode="numeric"
                value={seed}
                onChange={(e) => setSeed(e.target.value)}
              />
            </div>
          </div>

          <div className="actions-row">
            <button type="submit" className="btn btn--primary" disabled={saving}>
              {saving ? "Applying…" : "Apply Fault Policy"}
            </button>
            <button
              type="button"
              className="btn btn--secondary"
              disabled={saving}
              onClick={() => void handleReset()}
            >
              Reset Simulator
            </button>
          </div>
        </form>

        {statusMessage && (
          <div className="alert alert--ok" role="status" aria-live="polite">
            <p>{statusMessage}</p>
          </div>
        )}
        {errorMessage && (
          <div className="alert alert--danger" role="alert">
            <p>{errorMessage}</p>
          </div>
        )}
      </section>

      <section className="panel" aria-label="Expected ISO 20022 workflow timeline">
        <div className="panel-header">
          <h2>Workflow Execution Path</h2>
          <span className="pill">Temporal · 10 s SLA</span>
        </div>
        <p className="muted">
          Deterministic state transitions for the currently armed receiving-bank policy (
          <strong className="mono">{policy.mode}</strong>):
        </p>
        <ol className="timeline" aria-label="ISO 20022 workflow stages">
          {stages.map((stage) => (
            <li key={stage.step} className="timeline-item">
              <div>
                <strong>{stage.step}</strong>
                <div className="muted mono">{stage.iso}</div>
              </div>
              <span className={`pill pill--${stage.tone}`}>{stage.outcome}</span>
            </li>
          ))}
        </ol>
      </section>
    </div>
  );
}
