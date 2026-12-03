# ADR-0006: Single-Node k3s + Helm + Cloudflare Tunnel for Production

- **Status:** Accepted
- **Date:** 2026-12-03
- **Deciders:** EuroClear Instant Architecture
- **Related:** [ADR-0001](0001-go-payments-rust-vop.md), [ADR-0002](0002-immutable-ledger-outbox-debezium.md)

## Context and Problem Statement

EuroClear Instant must run as a realistic, production-hardened Kubernetes platform in the EU under `euroclear-instant.jasato.com` (with private operational UIs for Grafana, Temporal UI, and Redpanda Console) while keeping infrastructure cost predictable and minimizing public attack surface.

We must decide the compute topology, ingress/networking model, secret management, and CI/CD deployment architecture.

## Decision Drivers

- **Zero exposed application or Kubernetes API ports on the public internet:** Eliminate direct IPv4/IPv6 scanning against Traefik, Grafana, Temporal, or `kube-apiserver` (`6443`).
- **Predictable fixed monthly EU cost:** Single dedicated-vCPU EU VPS (Hetzner CCX33: 8 vCPU, 32 GiB RAM, ~55 €/month) instead of managed multi-AZ EKS/GKE + managed RDS + managed MSK (~600–1,200 €/month).
- **Production-grade Kubernetes hygiene:** Pod Security Admission (`restricted`), default-deny `NetworkPolicy`, CloudNativePG PITR backups to S3-compatible Hetzner Object Storage, SOPS+age encrypted secrets, and signed/SBOM-attested container images.
- **Cloudflare Universal SSL compatibility:** Free Universal SSL covers `*.jasato.com` (single-level subdomains only), not `grafana.euroclear-instant.jasato.com`.

## Considered Options

1. **Single-node Hetzner CCX33 running k3s (`v1.32.3+k3s1`) provisioned via OpenTofu 1.9 + Umbrella Helm Chart + CloudNativePG + outbound-only Cloudflare Tunnel & Access.**
2. **Docker Compose directly on a VPS with Caddy/Nginx reverse proxy.**
3. **Managed Kubernetes (EKS / GKE / Scaleway Kapsule) + Managed PostgreSQL + Managed Kafka.**

## Decision Outcome

Chosen option: **Option 1 — Single-node Hetzner CCX33 k3s + OpenTofu + Helm + CloudNativePG + Cloudflare Tunnel**.

### Architecture Highlights

- **Infrastructure as Code (`infra/tofu/`):**
  - OpenTofu 1.9 with native AES-GCM state encryption on Hetzner Object Storage (S3).
  - `hetzner-k3s` module: Ubuntu 24.04 hardened via cloud-init (`00-hardening.conf` SSH drop-in, `fail2ban` systemd, `rp_filter=2`, `unattended-upgrades`, k3s binary verified by SHA-256, `audit-policy.yaml`). Hetzner Firewall allows **only `22/tcp`** from an explicit admin CIDR (`>= /24` IPv4 / `>= /48` IPv6); ports `80`, `443`, and `6443` are **closed** on the VPS firewall.
  - `cloudflare-edge` module: outbound-only Cloudflare Tunnel (`cloudflared` 2 replicas + PDB), 5 single-level CNAMEs (`euroclear-instant.jasato.com`, `euroclear-instant-grafana.jasato.com`, `euroclear-instant-temporal.jasato.com`, `euroclear-instant-redpanda.jasato.com`, `euroclear-instant-k8s.jasato.com`), Cloudflare WAF rate-limiting on `/api/*`, Cloudflare Access email allowlist for ops UIs, and a dedicated Cloudflare Access Service Token for TCP access to `kube-apiserver` from GitHub Actions.
- **Kubernetes & Helm (`deploy/helm/euroclear-instant/`, `deploy/platform/`):**
  - Namespaces segmented by trust boundary (`euroclear`, `data`, `traefik`, `cloudflare`, `observability`) with PSA `restricted` enforced on `euroclear` and `cloudflare` (`baseline` enforce + `restricted` audit/warn on `data`, `observability`, and `traefik`; `deploy/platform/namespaces.yaml`) and validated in CI against `kind` v1.32.3.
  - Default-deny `NetworkPolicy` with per-workload egress rules (e.g., only `payments-api`, `payments-worker`, `fraud-detector`, `reconciliation`, and `sanctions-screener` may reach PostgreSQL `5432`; only `otel-collector` may scrape `vop-service:8081`).
  - CloudNativePG (`cnpg/cloudnative-pg` 0.23.2, Postgres 16 with `wal_level=logical` + daily `ScheduledBackup` + continuous WAL archiving to S3 + documented PITR restore test `scripts/verify-restore.sh`).
- **Supply Chain & Atomic Deploy (`.github/workflows/images.yml`, `deploy.yml`):**
  - 7 `linux/amd64` images scanned with Trivy (`CRITICAL` blocks push), SPDX SBOM generated with Syft, pushed to GHCR, keyless-signed & attested with Sigstore Cosign.
  - `deploy.yml` opens `cloudflared access tcp`, authenticates as least-privilege `ci-deployer` RBAC (`euroclear` namespace only), runs `helm upgrade --atomic --wait`, executes `tests/smoke/prod.hurl`, and automatically rolls back to the last `deployed` revision if smoke fails.

### Consequences

- **Positive:** Full Kubernetes operational fidelity (CNPG, PSA `restricted`, NetworkPolicies, Helm atomic rollback, OTel Collector) at single-VPS cost with zero public attack surface on k8s/app ports; reproducible locally via Docker Compose (WSL2) and `k3d`/`kind`.
- **Negative (Honest Single-Node Trade-Off):** A single VPS is a single point of failure (no multi-AZ HA failover; HPA disabled on single-node `values-prod.yaml`) and shares I/O between PostgreSQL, Temporal, and Redpanda (saturating single-node E2E settlement around ~40 TPS locally; see [load-baseline.md](../results/load-baseline.md)).
- **Scaling Path to Regulated Production (300–500+ TPS & Multi-AZ HA):**
  1. Promote to a 3-node multi-AZ Kubernetes control/worker cluster with dedicated CNPG primary + synchronous standby (`instances: 3`, PgBouncer transaction pooler) separated from Temporal's persistence database.
  2. Enable Helm HPA (`autoscaling.enabled=true`) and PDBs (`pdb.enabled=true`) for `payments-api`, `payments-worker`, and `vop-service`.
  3. Shard the settlement omnibus into 16 sub-accounts (`settlement_00..15`) to remove single-row `account_heads` lock serialization.

## Pros and Cons of Rejected Options

- **Docker Compose on VPS:** Simpler initially, but lacks CNPG automated WAL archiving/PITR, declarative `NetworkPolicy` segmentation, PSA `restricted`, Helm atomic rollbacks, and Kubernetes parity expected in Senior/Staff FinTech & Platform roles.
- **Managed Cloud Kubernetes + Managed DBs:** Eliminates single-node SPOF, but increases portfolio operating cost by >10× with idle managed services. The OpenTofu + Helm separation ensures the exact same Helm chart and manifests can target managed Kubernetes without refactoring application code.
