# Platform Manifests & Upstream Helm Values (`deploy/platform/`)

This directory holds the cluster-level platform components installed on the Hetzner CCX33 single-node k3s cluster (provisioned by `infra/tofu/`) prior to installing the `euroclear-instant` umbrella Helm chart (`deploy/helm/euroclear-instant/`).

## Memory Budget (32 GiB RAM total on CCX33)

| Layer | Component | Memory Limit |
|---|---|---|
| Host / k3s | OS + k3s + containerd + CoreDNS | ~3 GiB |
| Ingress / Edge | Traefik (1) + `cloudflared` (2) | ~0.5 GiB |
| Data | CNPG PostgreSQL 16 (4 GiB) + Redis (1 GiB) + Redpanda + Console (3.25 GiB) + Debezium (1 GiB) + Temporal + UI (2.5 GiB) | ~11.75 GiB |
| Application | 7 EuroClear Instant services (2.625 GiB steady-state) + Sanctions CronJob (0.5 GiB transient) | ~3.1 GiB |
| Observability | OTel Collector + Grafana LGTM (Phase 6) | ~4 GiB |
| Headroom | Page cache, rolling updates, bursts | ~9.6 GiB |

## Bootstrap Order (Fresh k3s Cluster)

1. **Namespaces & Pod Security Admission (`restricted` on `euroclear` and `cloudflare`)**:
   ```bash
   kubectl apply -f deploy/platform/namespaces.yaml
   ```
2. **Least-Privilege CI/CD RBAC (`ci-deployer` scoped to `euroclear` only)**:
   ```bash
   kubectl apply -f deploy/platform/rbac/ci-deployer-rbac.yaml
   ```
3. **Internal Traefik Ingress Controller (ClusterIP on port 80, container port 8000)**:
   ```bash
   helm repo add traefik https://traefik.github.io/charts && helm repo update
   helm upgrade --install traefik traefik/traefik --version 34.4.1 \
     -n traefik -f deploy/platform/traefik/values.yaml --wait
   kubectl apply -f deploy/platform/traefik/ops-ingresses.yaml
   ```
4. **Cloudflare Tunnel Connector (`cloudflared`)**:
   Create SOPS-encrypted secret `cloudflared-tunnel` in namespace `cloudflare`, decrypt/apply, then:
   ```bash
   kubectl apply -f deploy/platform/cloudflared/deployment.yaml
   ```
5. **CloudNativePG Operator, PostgreSQL 16 Cluster & Daily Scheduled Backup**:
   ```bash
   helm repo add cnpg https://cloudnative-pg.github.io/charts && helm repo update
   helm upgrade --install cnpg cnpg/cloudnative-pg --version 0.23.2 \
     -n cnpg-system --create-namespace --wait
   # Apply SOPS-decrypted secrets `euroclear-pg-app` and `cnpg-s3-creds` in namespace `data`, then:
   kubectl apply -f deploy/platform/cnpg/cluster.yaml
   kubectl apply -f deploy/platform/cnpg/scheduled-backup.yaml
   ```
6. **Redis, Redpanda & Temporal**:
   ```bash
   # Apply SOPS-decrypted secret `redis-auth` (key `redis-password`) in namespace `data`, then:
   helm upgrade --install redis oci://registry-1.docker.io/bitnamicharts/redis --version 20.11.3 \
     -n data -f deploy/platform/redis/values.yaml --wait
   helm repo add redpanda https://charts.redpanda.com && helm repo update
   helm upgrade --install redpanda redpanda/redpanda --version 5.10.2 \
     -n data -f deploy/platform/redpanda/values.yaml --wait
   helm repo add temporal https://go.temporal.io/helm-charts && helm repo update
   helm upgrade --install temporal temporal/temporal --version 1.0.0 \
     -n data -f deploy/platform/temporal/values.yaml --wait
   ```
7. **EuroClear Instant Application Chart (runs PostgreSQL migrations including `public.outbox`)**:
   ```bash
   # Apply SOPS-decrypted `euroclear-instant-secrets` in namespace `euroclear`, then:
   helm upgrade --install euroclear-instant deploy/helm/euroclear-instant \
     -n euroclear -f deploy/helm/euroclear-instant/values-prod.yaml --atomic --wait
   ```
8. **Debezium Server CDC (must run AFTER `payments-api` migrations create `public.outbox`)**:
   ```bash
   kubectl apply -f deploy/platform/debezium/deployment.yaml
   ```
