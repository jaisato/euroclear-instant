# Runbook: Secrets Rotation

> **Related**: [Secrets Management (SOPS + age)](../secrets-management.md) · [Platform Manifests](../../deploy/platform/README.md)

## Rotation Schedule

| Secret | Recommended Cadence | Zero-Downtime? |
|---|---|---|
| PostgreSQL `ledger` password (`euroclear-pg-app`, `euroclear-instant-secrets`) | 90 days / on compromise | Brief reconnect during rollout |
| Redis password (`redis-auth`, `euroclear-instant-secrets`) | 90 days / on compromise | Brief reconnect during rollout |
| Cloudflare Access Service Token (`CF_ACCESS_CLIENT_ID` / `SECRET`) | 90 days (auto-renew warning at 30 days) | Yes |
| Cloudflare Tunnel Token (`cloudflared-tunnel`) | 180 days / on compromise | Yes (2 replicas) |
| CI `ci-deployer` ServiceAccount token (`KUBECONFIG_CI_B64`) | 90 days / on compromise | Yes |
| SOPS `age` keypair (`SOPS_AGE_KEY`) | 180 days / on operator offboarding | Yes |

## 1. Rotate PostgreSQL `ledger` Password

1. Generate a new 32-character alphanumeric secret (`openssl rand -base64 32 | tr -dc 'A-Za-z0-9' | head -c 32`).
2. Update the role password inside CNPG PostgreSQL first:
   ```bash
   kubectl exec -it euroclear-pg-1 -n data -- \
     psql -U postgres -c "ALTER ROLE ledger WITH PASSWORD '<NEW_PASSWORD>';"
   ```
3. Update and re-encrypt both SOPS files:
   - `euroclear-pg-app` in namespace `data` (used by CNPG, Debezium, Temporal)
   - `euroclear-instant-secrets` in namespace `euroclear` (`DATABASE_URL`)
   ```bash
   sops deploy/platform/cnpg/pg-app.sops.yaml
   sops deploy/helm/euroclear-instant/secrets.prod.sops.yaml
   sops -d deploy/platform/cnpg/pg-app.sops.yaml | kubectl apply -f -
   sops -d deploy/helm/euroclear-instant/secrets.prod.sops.yaml | kubectl apply -f -
   ```
4. Roll workloads cleanly:
   ```bash
   kubectl rollout restart deployment -n euroclear \
     euroclear-instant-payments-api euroclear-instant-payments-worker \
     euroclear-instant-fraud-detector euroclear-instant-reconciliation
   kubectl rollout restart deployment/debezium -n data
   kubectl rollout restart deployment -n data -l app.kubernetes.io/name=temporal
   ```
5. Verify `/api/audit/ledger` returns `invariants.ok == true` and Debezium `/q/health/ready` returns `UP`.

## 2. Rotate Redis Password

1. Update `redis-auth` (`data`) and `euroclear-instant-secrets` (`euroclear`) via SOPS and apply.
2. Restart Redis and dependent workloads:
   ```bash
   kubectl rollout restart statefulset/redis-master -n data
   kubectl rollout restart deployment -n euroclear \
     euroclear-instant-payments-api euroclear-instant-fraud-detector
   ```
3. Verify `payments-api` `/readyz` returns `200` (includes Redis sanctions directory ping) and re-run a one-off `sanctions-screener` job so Redis has the latest EU sanctions set:
   ```bash
   kubectl create job --from=cronjob/euroclear-instant-sanctions-screener sanctions-refresh -n euroclear
   ```

## 3. Rotate Cloudflare Access Service Token (CI)

1. Trigger token rotation in OpenTofu (`infra/tofu/modules/cloudflare-edge` sets `min_days_for_renewal = 30`):
   ```bash
   cd infra/tofu
   tofu apply -replace='module.cloudflare_edge.cloudflare_zero_trust_access_service_token.ci_k8s'
   ```
2. Extract the new client ID & secret (`tofu output -raw ci_k8s_access_client_id` / `ci_k8s_access_client_secret`) and update GitHub `production` Environment secrets `CF_ACCESS_CLIENT_ID` and `CF_ACCESS_CLIENT_SECRET`.
3. Verify via a manual `workflow_dispatch` run of `Deploy Production` with `dry_run: true`.

## 4. Rotate `ci-deployer` Kubernetes Token (`KUBECONFIG_CI_B64`)

1. Mint a new time-bounded token for `ServiceAccount/ci-deployer` in namespace `euroclear` (or recreate its token Secret if using a long-lived bound Secret):
   ```bash
   kubectl create token ci-deployer -n euroclear --duration=2160h
   ```
2. Update the kubeconfig pointing to `https://127.0.0.1:16443`, base64-encode it (`base64 -w0`), and update `KUBECONFIG_CI_B64` in the GitHub `production` Environment.
3. Verify with `Deploy Production` (`dry_run: true`).

## 5. Rotate SOPS `age` Key

1. Generate a new keypair: `age-keygen -o ~/.config/sops/age/keys-new.txt`.
2. Add the new public key (`age1...`) to `.sops.yaml`, re-encrypt every `*.sops.yaml` file with `sops updatekeys -y <file>`, remove the compromised/old public key from `.sops.yaml`, and run `sops updatekeys -y` once more.
3. Update `SOPS_AGE_KEY` in the GitHub `production` Environment and commit the re-encrypted files via PR.
