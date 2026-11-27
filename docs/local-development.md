# Local development (WSL2 + native Docker Engine)

## Prerequisites

| Tool | Version | Notes |
|---|---|---|
| WSL2 distro | Ubuntu 24.04+ | Keep the repository on the Linux filesystem (`~/projects`), never under `/mnt/c`. |
| Docker Engine | 29+ with Compose v2 | Native engine inside WSL2 (no Docker Desktop). Enable systemd in `/etc/wsl.conf`. |
| Go | see `services/payments/go.mod` | Only needed to run tests outside containers. |
| Node.js | 24 LTS | Only needed to run console tests outside containers. |
| Rust | optional | Without a local toolchain, `scripts/cargo.sh` runs cargo in the `rust` image. |

Recommended `%UserProfile%\.wslconfig` (the full stack uses ~6 GB):

```ini
[wsl2]
memory=16GB
processors=8
```

`/etc/wsl.conf` inside the distro:

```ini
[boot]
systemd=true
```

Install Docker Engine from Docker's apt repository, then `sudo usermod -aG docker $USER` and restart
the distro (`wsl --shutdown`).

## Environment profiles

`deploy/compose/compose.yaml` groups services into profiles:

| Profile | Services |
|---|---|
| `infra` | PostgreSQL 19 (`wal_level=logical`), Redis 8, Redpanda + Console, Temporal 1.32 (Postgres-backed) + UI |
| `apps` | `payments-api` (Go), `vop-service` (Rust), `console` (Next.js), built from local Dockerfiles |
| `jobs` | One-shot batch jobs such as `sanctions-screener` (run via `make sanctions-run`) |
| `obs` | `grafana/otel-lgtm`: OTel Collector, Prometheus, Tempo, Loki and Grafana in one container |
| `chaos` | Toxiproxy with proxies for Postgres, Redis, Redpanda and the VoP service |

Temporal does not use the deprecated `auto-setup` image: `temporal-schema` applies the SQL schema
idempotently and `temporal-namespace` creates the `payments` namespace once the frontend is
healthy.

## Commands

```bash
make up         # infra + apps + obs, images built locally, waits for healthchecks
make smoke      # end-to-end checks of the running stack (OBS=1 includes Grafana)
make up-infra   # only Postgres, Redis, Redpanda, Temporal (run services from your IDE)
make dev        # infra + apps with hot reload (air, cargo-watch, next dev)
make logs S=temporal
make ps
make down       # stop, keep volumes
make reset      # stop and delete volumes (databases, topics, Temporal history)
```

Quality gates run without containers:

```bash
make lint test cover
```

## Ports

Host ports use a dedicated 2xxxx range so the stack can run next to other local projects.
Override any of them in `deploy/compose/.env` (copy `.env.example`).

| Service | URL / address |
|---|---|
| Console | http://localhost:23000 |
| Payments API | http://localhost:28080 (`/livez`, `/readyz`, `/v1/info`) |
| VoP service | http://localhost:28081 (`/livez`, `/readyz`, `/v1/info`) |
| Temporal UI | http://localhost:28233 |
| Temporal frontend (gRPC) | localhost:27233 |
| Redpanda Console | http://localhost:28088 |
| Kafka API (Redpanda) | localhost:29092 |
| Schema Registry | http://localhost:29081 |
| Pandaproxy (Redpanda HTTP) | http://localhost:29082 |
| Redpanda Admin API | http://localhost:29644 |
| PostgreSQL | localhost:25432 (`postgres` / `ledger` / `temporal`) |
| Redis | localhost:26379 |
| Grafana (obs) | http://localhost:23001 (admin / admin) |
| OTLP gRPC / HTTP (obs) | localhost:24317 / localhost:24318 |
| Toxiproxy API (chaos) | http://localhost:28474 |

## Troubleshooting

- **`port is already allocated`**: another stack uses the port; set a different value in
  `deploy/compose/.env`.
- **Slow first `make dev` for Rust**: `cargo-watch` is installed into a cached volume on first run.
- **Clock skew after laptop sleep** (Temporal timers, TLS): `sudo hwclock -s` inside WSL2.
- **gRPC DNS timeouts on WSL2 (`temporal` CLI)**: Docker's embedded DNS on WSL2 can stall on
  `_grpclb` SRV queries; `TEMPORAL_ADDRESS=passthrough:///temporal:7233` bypasses SRV lookups.
- **Out of memory**: raise `memory` in `.wslconfig` or skip the `obs` profile (`make up-ci`).
