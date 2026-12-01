# Runbook: PostgreSQL Backup & PITR Restore (CloudNativePG)

> **Alerts**: `CNPGBackupStale`, `CNPGWalArchivingFailing`, `DebeziumReplicationSlotInactive`, `DebeziumWalLagHigh`  
> **Manifests**: [`cluster.yaml`](../../deploy/platform/cnpg/cluster.yaml) · [`scheduled-backup.yaml`](../../deploy/platform/cnpg/scheduled-backup.yaml) · [`restore-test-cluster.yaml`](../../deploy/platform/cnpg/restore-test-cluster.yaml)

## Architecture Summary

- **Primary cluster**: CloudNativePG `Cluster/euroclear-pg` (PostgreSQL 16.8, namespace `data`, `wal_level: logical`).
- **Continuous WAL archiving**: gzip-compressed WAL shipped to Hetzner Object Storage (`s3://euroclear-instant-backups/cnpg`).
- **Daily base backups**: `ScheduledBackup/euroclear-pg-daily` runs at `02:00 UTC` with `30d` retention.

## 1. Triage Backup or WAL Archiving Failures

```bash
kubectl describe cluster euroclear-pg -n data
kubectl get scheduledbackup,backup -n data
kubectl logs -n data -l cnpg.io/cluster=euroclear-pg -c postgres --tail=200 | grep -iE 'barman|archive|wal|error'
```

Common causes:
1. **Invalid S3 credentials**: verify `Secret/cnpg-s3-creds` (`ACCESS_KEY_ID`, `ACCESS_SECRET_KEY`) in namespace `data` and confirm the Hetzner Object Storage bucket `euroclear-instant-backups` exists.
2. **Inactive Debezium slot retaining WAL**:
   ```bash
   kubectl exec euroclear-pg-1 -n data -- \
     psql -U postgres -d ledger -c "SELECT slot_name, active, pg_size_pretty(pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn)) AS retained_wal FROM pg_replication_slots;"
   ```
   If `dbz_outbox_slot` is `active = false`, inspect `kubectl logs deployment/debezium -n data` and restart Debezium (`kubectl rollout restart deployment/debezium -n data`). **Never drop the replication slot** unless you accept resnapshotting `public.outbox`.

## 2. Trigger an On-Demand Base Backup

```bash
kubectl apply -f - <<'EOF'
apiVersion: postgresql.cnpg.io/v1
kind: Backup
metadata:
  name: euroclear-pg-manual-backup
  namespace: data
spec:
  cluster:
    name: euroclear-pg
EOF
kubectl get backup euroclear-pg-manual-backup -n data -w
```

## 3. Monthly Non-Destructive Restore Drill (PITR Verification)

Run the automated verification script (spins up ephemeral `euroclear-pg-restore-test`, validates double-entry invariants with `ledgerctl verify --json`, checks table counts, and cleans up):

```bash
# Dry-run check (no cluster mutation)
./scripts/verify-restore.sh --dry-run

# Live restore test to latest archived WAL
./scripts/verify-restore.sh

# Live Point-In-Time Recovery test to a specific UTC timestamp
./scripts/verify-restore.sh --target-time "2026-12-01 02:05:00.00000+00"
```

Expected output: `ok: true`, `unbalanced_journals: 0`, `negative_accounts: 0`, `mismatched_account_heads: 0`, `mismatched_active_holds: 0`.

## 4. Full Disaster Recovery Cutover (Corrupted or Lost Primary)

1. **Freeze writers** so no new transfers hit the broken cluster:
   ```bash
   kubectl scale deployment -n euroclear --replicas=0 \
     euroclear-instant-payments-api euroclear-instant-payments-worker \
     euroclear-instant-fraud-detector euroclear-instant-reconciliation
   kubectl scale deployment/debezium -n data --replicas=0
   ```
2. **Verify recovery target** with `./scripts/verify-restore.sh --target-time "<TIMESTAMP>" --keep-cluster` and confirm `ledgerctl verify --json` reports `ok: true`.
3. **Replace primary cluster**:
   - Delete the damaged `Cluster/euroclear-pg` (`kubectl delete cluster euroclear-pg -n data`).
   - Recreate `Cluster/euroclear-pg` with `spec.bootstrap.recovery` pointing to `serverName: euroclear-pg` (and `recoveryTarget.targetTime` if rolling back before logical corruption).
   - Re-apply `ALTER ROLE ledger WITH REPLICATION;` if needed and verify `temporal` / `temporal_visibility` databases exist.
4. **Restore writers & CDC**:
   ```bash
   kubectl scale deployment -n euroclear --replicas=1 \
     euroclear-instant-payments-api euroclear-instant-payments-worker \
     euroclear-instant-fraud-detector euroclear-instant-reconciliation
   kubectl scale deployment/debezium -n data --replicas=1
   ```
5. **Post-cutover verification**:
   - Run `tests/smoke/prod.hurl` against `https://euroclear-instant.jasato.com`.
   - Trigger a fresh reconciliation pass and confirm zero breaks in `/api/reconciliation/report`.
