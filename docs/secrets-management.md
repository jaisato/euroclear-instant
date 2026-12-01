# Secrets Management (SOPS + age)

EuroClear Instant never stores plaintext credentials in Git. All Kubernetes `Secret` manifests committed for cluster deployment are encrypted at rest with [Mozilla SOPS](https://github.com/getsops/sops) using [age](https://github.com/FiloSottile/age) keys, encrypting only `data` and `stringData` fields so diffs remain reviewable.

## Secret Inventory

| Kubernetes Secret | Namespace | Keys | Consumed By |
|---|---|---|---|
| `euroclear-instant-secrets` | `euroclear` | `DATABASE_URL`, `REDIS_URL` | `payments-api`, `payments-worker`, `fraud-detector`, `reconciliation`, `sanctions-screener` |
| `euroclear-pg-app` | `data` | `username`, `password` | CNPG `euroclear-pg`, Debezium, Temporal |
| `cnpg-s3-creds` | `data` | `ACCESS_KEY_ID`, `ACCESS_SECRET_KEY` | CNPG WAL archiving & base backups (Hetzner Object Storage) |
| `redis-auth` | `data` | `redis-password` | Redis standalone chart |
| `cloudflared-tunnel` | `cloudflare` | `TUNNEL_TOKEN` | `cloudflared` Deployment (from `tofu output -raw cloudflare_tunnel_token`) |

## One-Time Setup

1. Generate an `age` keypair for the operator and a dedicated keypair for GitHub Actions CI:
   ```bash
   mkdir -p ~/.config/sops/age
   age-keygen -o ~/.config/sops/age/keys.txt
   chmod 600 ~/.config/sops/age/keys.txt
   ```
2. Record **only the `age1...` public keys** in `.sops.yaml` (comma-separated).
3. Store the CI private key (`AGE-SECRET-KEY-...`) in the GitHub `production` Environment secret `SOPS_AGE_KEY`. Never commit private keys to the repository.

## Encrypting & Applying Secrets

1. Copy the template:
   ```bash
   cp deploy/helm/euroclear-instant/secrets.example.yaml \
      deploy/helm/euroclear-instant/secrets.prod.sops.yaml
   ```
2. Populate real values locally, then encrypt in place:
   ```bash
   sops -e -i deploy/helm/euroclear-instant/secrets.prod.sops.yaml
   ```
3. Apply directly to the cluster without writing plaintext to disk:
   ```bash
   sops -d deploy/helm/euroclear-instant/secrets.prod.sops.yaml | kubectl apply -f -
   ```

## Key Rotation

See `docs/runbooks/secrets-rotation.md` (PR 5.4) for the step-by-step rotation procedure covering `age` keys, PostgreSQL/Redis passwords, Cloudflare Tunnel tokens, and Cloudflare Access Service Tokens.
