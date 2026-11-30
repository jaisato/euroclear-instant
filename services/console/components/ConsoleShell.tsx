"use client";

import { useRef, useState } from "react";
import { FaultInjectorPanel } from "@/components/FaultInjectorPanel";
import { FraudAndReconPanel } from "@/components/FraudAndReconPanel";
import { LedgerAuditPanel } from "@/components/LedgerAuditPanel";
import { TransferSimulator } from "@/components/TransferSimulator";
import type { ServiceInfo } from "@/lib/config";

export type PublicServiceInfo = Pick<ServiceInfo, "environment" | "version">;

type TabId = "transfer" | "faults" | "audit";

const TABS: readonly { id: TabId; label: string }[] = [
  { id: "transfer", label: "Transfer Simulator" },
  { id: "faults", label: "Fault Injection & Timeline" },
  { id: "audit", label: "Ledger, Fraud & Reconciliation" },
];

type ConsoleShellProps = {
  info: PublicServiceInfo;
};

export function ConsoleShell({ info }: ConsoleShellProps) {
  const [activeTab, setActiveTab] = useState<TabId>("transfer");
  const tabRefs = useRef<Array<HTMLButtonElement | null>>([]);

  function handleTabKeyDown(index: number, event: React.KeyboardEvent<HTMLButtonElement>) {
    let nextIndex = index;
    if (event.key === "ArrowRight") {
      nextIndex = (index + 1) % TABS.length;
    } else if (event.key === "ArrowLeft") {
      nextIndex = (index - 1 + TABS.length) % TABS.length;
    } else if (event.key === "Home") {
      nextIndex = 0;
    } else if (event.key === "End") {
      nextIndex = TABS.length - 1;
    } else {
      return;
    }
    event.preventDefault();
    const nextTab = TABS[nextIndex];
    if (nextTab) {
      setActiveTab(nextTab.id);
      tabRefs.current[nextIndex]?.focus();
    }
  }

  return (
    <div className="shell">
      <a className="skip-link" href="#console-main">
        Skip to main content
      </a>

      <header className="topbar">
        <div className="brand">
          <h1>EuroClear Instant</h1>
          <p className="brand-subtitle">
            Distributed SEPA Instant (ISO 20022) clearinghouse simulator
          </p>
        </div>
        <div className="env-meta" aria-label="Runtime metadata">
          <span className="pill">{info.environment}</span>
          <span className="pill">v{info.version}</span>
          <span className="pill pill--ok">SCT Inst · EUR</span>
        </div>
      </header>

      <p className="disclaimer" role="note">
        Simulated European PSP environment — no real funds, accounts, or payment scheme
        connections. Educational project, not affiliated with Euroclear or any payment scheme.
      </p>

      <div className="tablist" role="tablist" aria-label="Console workspaces">
        {TABS.map((tab, index) => {
          const selected = activeTab === tab.id;
          return (
            <button
              key={tab.id}
              ref={(el) => {
                tabRefs.current[index] = el;
              }}
              id={`tab-${tab.id}`}
              type="button"
              role="tab"
              className="tab"
              aria-selected={selected}
              aria-controls={`panel-${tab.id}`}
              tabIndex={selected ? 0 : -1}
              onClick={() => setActiveTab(tab.id)}
              onKeyDown={(e) => handleTabKeyDown(index, e)}
            >
              {tab.label}
            </button>
          );
        })}
      </div>

      <main id="console-main" className="main-content" tabIndex={-1}>
        <div
          id="panel-transfer"
          role="tabpanel"
          aria-labelledby="tab-transfer"
          tabIndex={0}
          hidden={activeTab !== "transfer"}
        >
          <TransferSimulator />
        </div>

        <div
          id="panel-faults"
          role="tabpanel"
          aria-labelledby="tab-faults"
          tabIndex={0}
          hidden={activeTab !== "faults"}
        >
          <FaultInjectorPanel active={activeTab === "faults"} />
        </div>

        <div
          id="panel-audit"
          role="tabpanel"
          aria-labelledby="tab-audit"
          tabIndex={0}
          hidden={activeTab !== "audit"}
        >
          <div className="audit-stack">
            <LedgerAuditPanel active={activeTab === "audit"} />
            <FraudAndReconPanel active={activeTab === "audit"} />
          </div>
        </div>
      </main>

      <footer className="footer">
        {info.environment} · v{info.version} · EuroClear Instant educational simulator · not
        affiliated with Euroclear or any payment scheme.
      </footer>
    </div>
  );
}
