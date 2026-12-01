# Runbook: Secrets Rotation

> **Related**: [Secrets Management (SOPS + age)](../secrets-management.md) · [Platform Manifests](../../deploy/platform/README.md)

## Rotation Schedule

| Secret | Recommended Cadence | Zero-Downtime? |
|---|---|---|
| PostgreSQL `ledger` password (`euroclear-pg-app`, `euroclear-instant-secrets`) | 90 days / on compromise | Brief reconnect during rollout |
| Redis password (`redis-auth`, `euroclear-instant-secrets`) | 90 days / on compromise | Brief reconnect during rollout |
| Hetzner Object Storage S3 credentials (`cnpg-s3-creds`) | 180 days / on compromise | Yes |
| Cloudflare Access Service Token (`CF_ACCESS_CLIENT_ID` / `SECRET`) | 90 days (auto-renew warning at 30 days) | Yes |
| Cloudflare Tunnel Token (`cloudflared-tunnel`) | 180 days / on compromise | Yes (2 replicas) |
| CI `ci-deployer` ServiceAccount token (`KUBECONFIG_CI_B64`) | 90 days / on compromise | Yes |
| SOPS `age` keypair (`SOPS_AGE_KEY`) | 180 days / on operator offboarding | Yes |

## 1. Rotate PostgreSQL `ledger` Password

1. Generate a new 32-character alphanumeric secret (`openssl rand -base64 48 | tr -dc 'A-Za-z0-9' | head -c 32`).
2. Update and apply **both** SOPS-encrypted Kubernetes Secrets **first** (running pods keep their existing env vars until restarted, avoiding a long auth-failure window while editing files):
   - `euroclear-pg-app` in namespace `data` (used by CNPG, Debezium, Temporal)
   - `euroclear-instant-secrets` in namespace `euroclear` (`DATABASE_URL`)
   ```bash
   sops deploy/platform/cnpg/pg-app.sops.yaml
   sops deploy/helm/euroclear-instant/secrets.prod.sops.yaml
   sops -d deploy/platform/cnpg/pg-app.sops.yaml | kubectl apply -f -
   sops -d deploy/helm/euroclear-instant/secrets.prod.sops.yaml | kubectl apply -f -
   ```
3. Rotate the role password interactively inside the active CNPG primary pod (using `\password ledger` avoids exposing the password in shell history, process argv, or PostgreSQL query logs):
   ```bash
   PG_POD="$(kubectl get pod -n data -l cnpg.io/cluster=euroclear-pg,cnpg.io/instanceRole=primary -o jsonpath='{.items[0].metadata.name}')"
   kubectl exec -it "$PG_POD" -n data -c postgres -- psql -U postgres -c '\password ledger'
   ```
4. Immediately roll workloads so they pick up the new Secret values:
   ```bash
   kubectl rollout restart deployment -n euroclear \
     euroclear-instant-payments-api euroclear-instant-payments-worker \
     euroclear-instant-fraud-detector euroclear-instant-reconciliation
   kubectl rollout restart deployment/debezium -n data
   kubectl rollout restart deployment -n data -l app.kubernetes.io/name=temporal
   ```
5. Verify `'https://euroclear-instant.jasato.com/api/audit/ledger?limit=5'` returns `invariants.ok == true` and Debezium `/q/health/ready` returns `UP`.

## 2. Rotate Redis Password

1. Generate a new secret (`openssl rand -base64 48 | tr -dc 'A-Za-z0-9' | head -c 32`), update `redis-auth` (`data`) and `euroclear-instant-secrets` (`euroclear`) via SOPS, and apply both.
2. Restart Redis and dependent workloads:
   ```bash
   kubectl rollout restart statefulset/redis-master -n data
   kubectl rollout restart deployment -n euroclear \
     euroclear-instant-payments-api euroclear-instant-fraud-detector
   ```
3. Verify `payments-api` `/readyz` returns `200` (includes Redis sanctions directory ping) and re-run a timestamped one-off `sanctions-screener` job so Redis holds the latest EU sanctions set:
   ```bash
   kubectl create job --from=cronjob/euroclear-instant-sanctions-screener \
     "sanctions-refresh-$(date -u +%Y%m%d-%H%M%S)" -n euroclear
   ```

## 3. Rotate Hetzner Object Storage S3 Credentials (`cnpg-s3-creds`)

1. Mint a new S3 access keypair in Hetzner Cloud Console scoped to `euroclear-instant-backups`.
2. Update `cnpg-s3-creds` (`ACCESS_KEY_ID`, `ACCESS_SECRET_KEY`) in namespace `data` via SOPS and apply.
3. Trigger an on-demand CNPG backup (see [PostgreSQL Backup & PITR Restore](postgres-backup-restore.md)) and confirm `phase: completed` before revoking the old S3 keypair.

## 4. Rotate Cloudflare Tunnel Token (`cloudflared-tunnel`)

1. Rotate the tunnel secret in OpenTofu (or recreate the tunnel credential if compromised):
   ```bash
   cd infra/tofu
   tofu apply -replace='module.cloudflare_edge.random_id.tunnel_secret'
   tofu output -raw tunnel_token
   ```
2. Update `Secret/cloudflared-tunnel` (`TUNNEL_TOKEN`) in namespace `cloudflare` via SOPS, apply it, and perform a rolling restart of the 2-replica Deployment:
   ```bash
   sops deploy/platform/cloudflared/tunnel.sops.yaml
   sops -d deploy/platform/cloudflared/tunnel.sops.yaml | kubectl apply -f -
   kubectl rollout restart deployment/cloudflared -n cloudflare
   kubectl rollout status deployment/cloudflared -n cloudflare
   ```
3. Verify `tests/smoke/prod.hurl` passes against `https://euroclear-instant.jasato.com`.

## 5. Rotate Cloudflare Access Service Token (CI)

1. Trigger token rotation in OpenTofu (`infra/tofu/modules/cloudflare-edge` sets `min_days_for_renewal = 30`):
   ```bash
   cd infra/tofu
   tofu apply -replace='module.cloudflare_edge.cloudflare_zero_trust_access_service_token.ci_deployer'
   ```
2. Extract the new client ID & secret (`tofu output -raw ci_access_client_id` / `tofu output -raw ci_access_client_secret`) and update GitHub `production` Environment secrets `CF_ACCESS_CLIENT_ID` and `CF_ACCESS_CLIENT_SECRET`.
3. Verify via a manual `workflow_dispatch` run of `Deploy Production` with `dry_run: true`.

## 6. Rotate `ci-deployer` Kubernetes Token (`KUBECONFIG_CI_B64`)

1. Mint a new time-bounded token for `ServiceAccount/ci-deployer` in namespace `euroclear`:
   ```bash
   kubectl create token ci-deployer -n euroclear --duration=2160h
   ```
2. Update the kubeconfig pointing to `https://127.0.0.1:16443`, base64-encode it (`base64 -w0`), and update `KUBECONFIG_CI_B64` in the GitHub `production` Environment.
3. Verify with `Deploy Production` (`dry_run: true`).

## 7. Rotate SOPS `age` Key

1. Generate a new keypair: `age-keygen -o ~/.config/sops/age/keys-new.txt`.
2. Add the new public key (`age1...`) to `.sops.yaml`, re-encrypt every `*.sops.yaml` file with `sops updatekeys -y <file>`, remove the old public key from `.sops.yaml`, and run `sops updatekeys -y` once more.
3. Update `SOPS_AGE_KEY` in the GitHub `production` Environment and commit the re-encrypted files via PR.
