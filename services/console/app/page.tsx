import { getServiceInfo } from "@/lib/config";

export const dynamic = "force-dynamic";

const CAPABILITIES = [
  {
    title: "Verification of Payee",
    body: "EPC VoP checks returning Match, Close Match, No Match or Not Possible before authorisation.",
  },
  {
    title: "10-second SEPA Instant",
    body: "Durable Temporal workflows that settle within the deadline or revert automatically.",
  },
  {
    title: "Double-entry ledger",
    body: "Immutable postings with zero-sum invariants and a transactional outbox for CDC.",
  },
  {
    title: "Fault injection",
    body: "Delay, drop or duplicate receiving-bank responses and audit how the engine reacts.",
  },
] as const;

export default function HomePage() {
  const info = getServiceInfo();
  return (
    <main>
      <h1>EuroClear Instant</h1>
      <p className="muted">
        Distributed SEPA Instant (ISO 20022) payments engine — interactive simulator.
      </p>
      <ul className="grid" aria-label="Capabilities">
        {CAPABILITIES.map((c) => (
          <li key={c.title} className="card">
            <h2>{c.title}</h2>
            <p className="muted">{c.body}</p>
          </li>
        ))}
      </ul>
      <footer className="muted">
        {info.environment} · v{info.version} · Educational project, not affiliated with Euroclear
        or any payment scheme.
      </footer>
    </main>
  );
}
