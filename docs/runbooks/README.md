# Operational Runbooks

Runbooks for operating **EuroClear Instant** on the Hetzner CCX33 single-node k3s cluster behind Cloudflare Tunnel & Cloudflare Access.

| Runbook | When to Use |
|---|---|
| [Secrets Rotation](secrets-rotation.md) | Scheduled or incident rotation of SOPS `age` keys, PostgreSQL/Redis/S3 credentials, Cloudflare Tunnel token, Cloudflare Access Service Token, or CI `kubeconfig`. |
| [PostgreSQL Backup & PITR Restore](postgres-backup-restore.md) | CNPG backup failures, WAL archiving lag, monthly restore drills (`scripts/verify-restore.sh`), or full disaster recovery cutover. |
| [Reconciliation Break Incident](reconciliation-break-incident.md) | Alert `ReconciliationBreakDetected`, SLA breach (`p99 > 10s`), or suspected ledger vs beneficiary bank divergence. |
| [Cloudflare Tunnel Outage](cloudflare-tunnel-outage.md) | Alert `CloudflareTunnelDown`, 502/503 on `euroclear-instant.jasato.com`, or CI unable to reach `euroclear-instant-k8s.jasato.com`. |

## Quick Diagnostics

```bash
# Cluster & application health
kubectl get pods -A
kubectl get cluster,scheduledbackup,backup -n data
kubectl get pods,pdb,networkpolicies -n cloudflare

# Accounting invariants & reconciliation status (via public Console BFF)
curl -fsS 'https://euroclear-instant.jasato.com/api/audit/ledger?limit=5' | jq '.invariants'
curl -fsS 'https://euroclear-instant.jasato.com/api/reconciliation/report' | jq '{latest_run, breaks, liquidity}'
```
