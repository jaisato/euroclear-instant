# EuroClear Instant

[🇪🇸 Leer en español](README.es.md)

Distributed **SEPA Instant (ISO 20022)** payments engine with **Verification of Payee (VoP)**,
sanctions pre-screening, durable 10-second orchestration with **Temporal**, an **immutable
double-entry ledger + Transactional Outbox**, CDC streaming with Debezium/Redpanda, parallel fraud
detection and 24/7 reconciliation.

> [!NOTE]
> Educational portfolio project. It is **not affiliated with Euroclear SA/NV**, the European
> Payments Council or any payment scheme, and it never moves real money: every bank is simulated.

## Why

Under Regulation (EU) 2024/886 (Instant Payments Regulation), euro-area payment service providers
must execute instant credit transfers 24/7/365 in under 10 seconds (or revert them), run a free
Verification of Payee before authorisation, and screen their customer base against EU sanctions
lists daily. A credited instant transfer is irrevocable, so a mishandled network timeout or a blind
retry produces duplicate payments or ledger drift. This project shows how to engineer that path for
strict accounting consistency, idempotency, fault tolerance and predictable latency.

## Components

| Path | Stack | Responsibility |
|---|---|---|
| `services/payments` | Go | Payments API, Temporal workers, double-entry ledger, ISO 20022, bank simulator, fraud & reconciliation consumers |
| `services/vop` | Rust (axum/tokio) | EPC VoP name-matching engine and sanctions pre-screening |
| `services/console` | Next.js + TypeScript | Transfer simulator, bank fault injector, ledger audit viewer |
| `deploy/` | Docker Compose, Helm, k3s | Local environment (WSL2), umbrella Helm chart, CNPG/Debezium/Temporal/Cloudflare platform manifests |
| `infra/` | OpenTofu | Hetzner CCX33 k3s node, firewall, Cloudflare Tunnel, DNS, WAF and Access |

## Quick start

```bash
make help     # list every target
make test     # run all test suites
make cover    # enforce >=95% line coverage per component
```

Rust tooling runs inside the official `rust` image when no local toolchain is installed
(`scripts/cargo.sh`). The full local environment (Docker Engine on WSL2) is documented in
[docs/local-development.md](docs/local-development.md).

## Project status

Built in phases, each feature in its own branch and pull request:

| Phase | Scope | Status |
|---|---|---|
| 0 | Foundations: monorepo, CI, local environment | ✅ Done |
| 1 | Double-entry ledger and ISO 20022 | ✅ Done |
| 2 | VoP (Rust) and sanctions pre-screening | ✅ Done |
| 3 | Temporal, outbox/CDC, fraud and reconciliation | ✅ Done |
| 4 | Console | ✅ Done |
| 5 | Production platform (Hetzner + k3s + Cloudflare) | ✅ Done |
| 6 | Observability, load and chaos evidence | ✅ Done |
| 7 | ADRs, C4 diagrams and measured results | ⏳ |

See [CONTRIBUTING.md](CONTRIBUTING.md) for the workflow and quality gates,
[docs/adr](docs/adr/README.md) for architecture decisions,
[docs/results/load-baseline.md](docs/results/load-baseline.md) and
[docs/results/chaos-invariants.md](docs/results/chaos-invariants.md) for measured load & chaos evidence, and
[docs/runbooks](docs/runbooks/README.md) for production operations & recovery runbooks.
