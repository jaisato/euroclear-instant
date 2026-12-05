# EuroClear Instant

[🇪🇸 Leer en español](README.es.md)

Distributed **SEPA Instant (ISO 20022)** credit-transfer engine engineered for **Regulation (EU) 2024/886** (Instant Payments Regulation): sub-3 ms **Rust Verification of Payee (VoP)**, fail-closed **EU sanctions pre-screening**, durable **10-second Temporal orchestration**, an **immutable double-entry PostgreSQL ledger + Transactional Outbox**, **Debezium/Redpanda CDC**, atomic **Redis Lua fraud detection**, **24/7 `camt.053` reconciliation**, **Next.js Console**, **OpenTelemetry LGTM observability**, and a hardened **Hetzner + k3s + Cloudflare Tunnel** production platform.

> [!NOTE]
> Educational portfolio project. It is **not affiliated with Euroclear SA/NV**, the European Payments Council (EPC), or any payment scheme, and it never moves real money: all responding banks are simulated.

---

## Why This Project Exists

Under Regulation (EU) 2024/886, euro-area Payment Service Providers (PSPs) must settle instant credit transfers **24/7/365 within 10 seconds** (or revert them), perform a free **Verification of Payee (VoP)** before payer authorization, and screen their customer base against **EU financial sanctions lists**. Because an instant credit transfer is irrevocable once credited, a poorly handled network timeout, dual write, or blind retry causes **duplicate payments**, **APP-fraud liability**, or **silent ledger drift**.

EuroClear Instant demonstrates how to engineer that entire path end-to-end with database-enforced zero-sum invariants, deterministic workflow orchestration, isolated degradation, ≥95 % automated test coverage across three languages, and reproducible load & chaos evidence.

---

## High-Level Architecture

```mermaid
flowchart LR
  user["Browser / k6 / Chaos"] -->|"HTTPS / SSE"| cf["Cloudflare Edge<br/>(WAF + Access + Tunnel)"]
  cf --> console["Console<br/>(Next.js 16 BFF + UI)"]
  console -->|"REST + traceparent"| api["payments-api<br/>(Go 1.27)"]
  api -->|"VoP <3ms (fail-open NOAP)"| vop["vop-service<br/>(Rust 1.100 axum)"]
  api -->|"Sanctions <1ms (fail-closed)"| redis["Redis 8<br/>(Sanctions + Fraud Lua)"]
  api -->|"ACID Double-Entry + Outbox"| pg["PostgreSQL 16/19<br/>(Zero-Sum Triggers)"]
  api -->|"Start SCTInstPayment"| temp["Temporal +<br/>payments-worker"]
  temp -->|"pacs.008 / pacs.028 / pacs.004"| bank["bank-simulator<br/>(ISO 20022 PSP)"]
  pg -->|"Logical WAL"| dbz["Debezium Server"] --> rp["Redpanda<br/>(payments.events.v1)"]
  rp --> fraud["fraud-detector<br/>(Go + Redis Lua)"]
  recon["reconciliation<br/>(24/7 Engine)"] -->|"REPEATABLE READ & camt.053"| pg
  recon --> bank
```

See [docs/architecture/c4-and-sequences.md](docs/architecture/c4-and-sequences.md) for full **C4 Levels 1–3** and the **3 transactional sequence diagrams** (happy path, 12 s timeout/uncertain protocol, and double-entry hold lifecycle), plus [docs/architecture/iso20022-glossary.md](docs/architecture/iso20022-glossary.md) for the ISO 20022 / EPC VoP reference.

---

## Measured Evidence & Quality Gates

All metrics below come from real local executions (WSL2 / Linux Docker Engine, 12 vCPU) and CI runs — no synthetic or unverified production numbers are claimed:

| Dimension | Measured Result | Evidence & Reproducibility |
|---|---|---|
| **Test Coverage (≥ 95 % CI Gate)** | **Go:** `95.0 %` (`2,970/3,126`) · **Rust:** `97.10 %` (`4,453/4,586`) · **Console TS:** `99.07 %` lines / `100 %` funcs / `90.44 %` branches | `make cover` · [ADR-0007](docs/adr/0007-95-percent-line-coverage-policy.md) |
| **VoP 1,000-Pair Accuracy** | **0.00 %** false `MTCH` (`0/400`) · **0.00 %** false `CMTC` (`0/400`) · **0.00 %** false `NMTC` (`0/600`) · **100 %** privacy invariant | `make vop-bench` · [vop-benchmark.md](docs/results/vop-benchmark.md) |
| **VoP Matching Latency** | Criterion release: **`1.015 µs`** (natural person) / **`2.600 µs`** (legal entity) · HTTP via `payments-api` @ 100 TPS: **`p99 = 2.25 ms`** (`< 5 ms` SLO) | `make vop-bench` · [vop-benchmark.md](docs/results/vop-benchmark.md) |
| **Sustained Load Baseline (k6)** | 20 TPS smoke: **`0.00 %` errors**, init `p50 = 27.45 ms` / `p99.9 = 207.32 ms`, E2E `p99 = 1.26 s` · 100 TPS stress (22,739 reqs): **`0.00 %` HTTP errors**, `0 €` drift (honest single-node ~40 TPS E2E ceiling documented) | `SMOKE=1 make load` · [load-baseline.md](docs/results/load-baseline.md) |
| **12 s Bank Timeout & Partition SLA** | **`100 %`** `< 10 s` reversion on partition · **`100 %`** `< 10 s` `uncertain` SLA guard on 12 s hang · **`0`** duplicate payments across concurrent `Idempotency-Key` retries | `make load-timeout` · [load-baseline.md](docs/results/load-baseline.md) |
| **Chaos & Accounting Invariants** | Fresh full-drain (`N=500`, Toxiproxy `5ms ± 5ms` on hot-path `redis`, 2 `SIGKILL` worker kills): **`0 €` drift**, **`0`** recon breaks, **`0`** SQL check violations · 10k burst (`14,988` reqs, `2,500` duplicate storms): **`0`** split-brain duplicates, **`0 €` drift** | `make chaos` · [chaos-invariants.md](docs/results/chaos-invariants.md) |
| **Supply Chain & K8s Security** | **83** K8s 1.32 manifests (`79` schema-validated + `4` CRDs skipped, `0` errors via `kubeconform`) · PSA `restricted` on `euroclear` & `cloudflare` · default-deny `NetworkPolicy` · **0 fixed CRITICAL** Trivy CVEs · Syft SPDX SBOM + keyless Sigstore Cosign signatures | `.github/workflows/{ci,images,deploy}.yml` · [ADR-0006](docs/adr/0006-single-node-k3s-helm-cloudflare-tunnel.md) |

---

## Repository Layout

| Path | Stack | Responsibility |
|---|---|---|
| [`services/payments`](services/payments) | Go 1.27 | `payments-api`, `payments-worker`, `bank-simulator`, `fraud-detector`, `reconciliation`, `ledgerctl`, `healthcheck`, ISO 20022 XSD validation, double-entry ledger, Temporal workflows |
| [`services/vop`](services/vop) | Rust 1.100 | `vop-core` (Unicode NFKD + JW/OSA/Phonetic + `vop-rules.toml`), `vop-service` (axum + per-PSP circuit breaker), `sanctions-screener` (EU FSF XML -> Redis) |
| [`services/console`](services/console) | Next.js 16 + TS | BFF proxy (W3C `traceparent`, SSE live status), transfer simulator (`MTCH`/`CMTC`/`NMTC`/`NOAP`), fault injector, ledger audit & reconciliation viewer, Playwright E2E |
| [`contracts/`](contracts) | OpenAPI, XSD, JSON Schema | ISO 20022 XSDs (`pacs.008`, `pacs.002`, `pacs.004`, `pacs.028`, `camt.056`), OpenAPI 3.1 specs, `payments.events.v1` schema |
| [`deploy/`](deploy) | Docker Compose, Helm, k3s | Local WSL2 Compose stack (`compose.yaml`, `compose.dev.yaml`, `compose.chaos.yaml`), umbrella Helm chart, CNPG / Debezium / Temporal / OTel / Cloudflare platform manifests |
| [`infra/tofu/`](infra/tofu) | OpenTofu 1.9 | Hetzner CCX33 hardened Ubuntu 24.04 + k3s provisioning, firewall (`22/tcp` admin CIDR only), Cloudflare Tunnel, 5 DNS CNAMEs, WAF & Cloudflare Access |
| [`tests/`](tests) | k6, Go, CSV, Hurl | 1,000-pair VoP evaluation dataset, k6 sustained & 12 s timeout suites, Go chaos driver + unit tests, production smoke tests |

---

## Quick Start (Local WSL2 / Linux Docker Engine)

```bash
# 1. Start the full local stack (PostgreSQL 19, Redis 8, Redpanda, Temporal, Debezium, Go/Rust/Next.js + Grafana LGTM)
make up

# 2. Run one EU sanctions pre-screening pass (required because sanctions screening is strictly fail-closed)
make sanctions-run

# 3. Verify every service + Grafana health end-to-end
OBS=1 make smoke
```

- **Console UI:** `http://localhost:23000`
- **Grafana LGTM (Dashboards + Tempo Traces):** `http://localhost:23001` (`admin` / `admin`)
- **Temporal UI:** `http://localhost:28233` · **Redpanda Console:** `http://localhost:28088`

### Everyday Commands

```bash
make help          # list every Makefile target
make lint          # Go (golangci-lint), Rust (clippy/fmt/deny), Web (eslint/tsc), OpenTofu (tflint) & Helm (kubeconform)
make test          # Go (-race, incl. chaos driver), Rust (incl. 1,000-pair VoP eval), Vitest
make cover         # enforce >=95% coverage per component (Go, Rust, Console)
make vop-bench     # run 1,000-pair VoP accuracy eval + Criterion micro-benchmarks
SMOKE=1 make load  # run k6 sustained SEPA Instant smoke check + ledgerctl verify
make load-timeout  # run k6 receiving-bank partition & 12s timeout SLA verification
make chaos         # run Toxiproxy + duplicate storm + SIGKILL worker chaos & invariants suite
make down          # stop containers (preserves local volumes)
```

Rust runs transparently inside the pinned official Docker image via `scripts/cargo.sh` when no local toolchain is installed. Full local setup details are in [docs/local-development.md](docs/local-development.md).

---

## Documentation Map

- **Architecture Decision Records (MADR 4):** [docs/adr/README.md](docs/adr/README.md)
  - [ADR-0001](docs/adr/0001-go-payments-rust-vop.md) — Go Payments Core + Rust VoP (vs Java 25 Virtual Threads)
  - [ADR-0002](docs/adr/0002-immutable-ledger-outbox-debezium.md) — Immutable Double-Entry Ledger + Transactional Outbox with Debezium
  - [ADR-0003](docs/adr/0003-temporal-10s-deadline-compensation.md) — Temporal for the 10-Second Deadline and Compensation
  - [ADR-0004](docs/adr/0004-uncertain-outcome-protocol-vop-degradation.md) — Uncertain-Outcome Protocol, VoP Degradation & Fail-Closed Sanctions
  - [ADR-0005](docs/adr/0005-parameterised-versioned-vop-rules.md) — Parameterised and Versioned VoP Rules (`vop-rules.toml`)
  - [ADR-0006](docs/adr/0006-single-node-k3s-helm-cloudflare-tunnel.md) — Single-Node k3s + Helm + Cloudflare Tunnel for Production
  - [ADR-0007](docs/adr/0007-95-percent-line-coverage-policy.md) — ≥95 % Line-Coverage Policy per Component
- **Architecture & Domain:** [C4 Levels 1–3 & Sequence Diagrams](docs/architecture/c4-and-sequences.md) · [ISO 20022 & EPC VoP Glossary](docs/architecture/iso20022-glossary.md)
- **Measured Results:** [VoP Accuracy & Latency](docs/results/vop-benchmark.md) · [k6 Load & 12 s Timeout Baseline](docs/results/load-baseline.md) · [Chaos & Accounting Invariants](docs/results/chaos-invariants.md)
- **Demo & Interview Prep:** [90-Second Demo Walkthrough & Technical Interview Guide](docs/demo-and-interview-guide.md)
- **Operations & Security:** [Local Development](docs/local-development.md) · [Secrets Management (SOPS + age)](docs/secrets-management.md) · [Production SRE Runbooks](docs/runbooks/README.md) · [Contributing & Quality Gates](CONTRIBUTING.md)

---

## Delivery Roadmap

Delivered incrementally in 8 phases across dedicated feature branches, independent reviews, and protected squash-merged pull requests:

| Phase | Scope | Status |
|---|---|---|
| 0 | Foundations: monorepo, CI/CD gates, local WSL2 Compose environment | ✅ Done |
| 1 | Immutable double-entry ledger, ISO 20022 XSD contracts, `ledgerctl` invariants | ✅ Done |
| 2 | Rust VoP matching engine (1,000-pair eval), per-PSP circuit breaker, EU sanctions pre-screening | ✅ Done |
| 3 | Temporal 10 s orchestration, bank simulator, Debezium/Redpanda CDC, Redis Lua fraud, 24/7 reconciliation | ✅ Done |
| 4 | Next.js Console (BFF, SSE live status, VoP UX, fault injector, ledger audit) + Playwright E2E | ✅ Done |
| 5 | Production platform (OpenTofu Hetzner CCX33 + k3s + Helm + CNPG + Cloudflare Tunnel + Cosign/SBOM + Runbooks) | ✅ Done |
| 6 | OpenTelemetry tracing & Grafana dashboards, k6 load & 12 s timeout verification, 10k chaos & invariants evidence | ✅ Done |
| 7 | ADRs 0001–0007, C4 & sequence diagrams, ISO 20022 glossary, VoP benchmark report, demo & interview guide | ✅ Done |

## License

[MIT](LICENSE).
