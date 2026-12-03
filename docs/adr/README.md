# Architecture Decision Records

Decisions are recorded with [MADR 4](https://adr.github.io/madr/). File names follow
`NNNN-short-title.md`. Records are immutable once accepted; a change of direction is a new ADR
that supersedes the old one.

| ADR | Title | Status | Date |
|---|---|---|---|
| [0001](0001-go-payments-rust-vop.md) | Go for the payments core, Rust for VoP (vs Java 25 Virtual Threads) | Accepted | 2026-12-03 |
| [0002](0002-immutable-ledger-outbox-debezium.md) | Immutable double-entry ledger + Transactional Outbox with Debezium | Accepted | 2026-12-03 |
| [0003](0003-temporal-10s-deadline-compensation.md) | Temporal for the 10-second deadline and compensation | Accepted | 2026-12-03 |
| [0004](0004-uncertain-outcome-protocol-vop-degradation.md) | Uncertain-outcome protocol and VoP degradation under the IPR | Accepted | 2026-12-03 |
| [0005](0005-parameterised-versioned-vop-rules.md) | Parameterised and versioned VoP matching rules | Accepted | 2026-12-03 |
| [0006](0006-single-node-k3s-helm-cloudflare-tunnel.md) | Single-node k3s + Helm + Cloudflare Tunnel for production | Accepted | 2026-12-03 |
| [0007](0007-95-percent-line-coverage-policy.md) | ≥95 % line-coverage policy per component | Accepted | 2026-12-03 |
