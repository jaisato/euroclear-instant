# Runbook: Cloudflare Tunnel Outage

> **Alerts**: `CloudflareTunnelReplicaDegraded`, `CloudflareTunnelDown`  
> **Manifests**: [`deploy/platform/cloudflared/deployment.yaml`](../../deploy/platform/cloudflared/deployment.yaml) · [`infra/tofu/modules/cloudflare-edge/`](../../infra/tofu/modules/cloudflare-edge/main.tf)

## Architecture Summary

The Hetzner CCX33 VPS exposes **zero public HTTP/HTTPS/Kubernetes ports** (Hetzner Cloud Firewall allows **only** SSH TCP `22` from `admin_ssh_cidrs`). All external traffic enters through two outbound-only `cloudflared` pods in namespace `cloudflare`:
- Public & ops HTTP hostnames (`euroclear-instant*.jasato.com`) → `http://traefik.traefik.svc.cluster.local:80` (post-DNAT pod port `8000`)
- CI Kubernetes API TCP tunnel (`euroclear-instant-k8s.jasato.com`) → `tcp://kubernetes.default.svc.cluster.local:443` (post-DNAT port `6443`)

## 1. Break-Glass Cluster Access (When `euroclear-instant-k8s.jasato.com` Is Down)

Because `cloudflared` also carries CI's `kubectl` tunnel, use the Hetzner SSH firewall allowlist for break-glass recovery:

```bash
ssh ops@<HETZNER_IPV4>
for ns in cloudflare traefik euroclear; do
  echo "=== namespace: ${ns} ==="
  sudo kubectl get pods -n "$ns"
done
```

## 2. Diagnose `cloudflared` & Traefik

```bash
# 1. Check cloudflared pod status & readiness (/ready on :2000)
sudo kubectl get pods,pdb,events -n cloudflare
sudo kubectl logs -n cloudflare -l app.kubernetes.io/name=cloudflared --tail=200

# 2. Check active HA connections directly on cloudflared metrics endpoint
sudo kubectl port-forward -n cloudflare svc/cloudflared-metrics 2000:2000 >/dev/null 2>&1 &
PF_PID=$!
for _ in $(seq 1 15); do
  bash -c '</dev/tcp/127.0.0.1/2000' 2>/dev/null && break
  sleep 1
done
curl -fsS http://127.0.0.1:2000/metrics | grep cloudflared_tunnel_ha_connections
kill "$PF_PID" 2>/dev/null || true

# 3. Check internal Traefik Ingress Controller (must be healthy on container port 8000 / Service 80)
sudo kubectl get pods,svc -n traefik
sudo kubectl get ingress -A
sudo kubectl logs -n traefik -l app.kubernetes.io/name=traefik --tail=100
```

## 3. Common Root Causes & Fixes

| Symptom | Root Cause | Fix |
|---|---|---|
| `cloudflared` CrashLoopBackOff with `Invalid tunnel token` | `Secret/cloudflared-tunnel` (`TUNNEL_TOKEN`) missing or rotated out-of-band | Re-apply SOPS-encrypted secret matching `tofu output -raw tunnel_token`, then `kubectl rollout restart deploy/cloudflared -n cloudflare`. |
| `cloudflared` connected, public site returns `502 Bad Gateway` | Traefik pod unhealthy, or `NetworkPolicy/cloudflared-default` blocking post-DNAT port `8000` | Verify `traefik` pod is `Ready` and `cloudflared-default` permits egress to namespace `traefik` on TCP `8000`. |
| Public site works, CI `Deploy Production` fails to reach `127.0.0.1:16443` | Cloudflare Access Service Token expired, or `NetworkPolicy/cloudflared-default` blocking post-DNAT port `6443` | Verify `CF_ACCESS_CLIENT_ID`/`SECRET` (see [Secrets Rotation](secrets-rotation.md)) and confirm TCP `6443` egress in `cloudflared-default`. |
| `QUIC` handshake timeouts in `cloudflared` logs | Upstream UDP `7844` congestion or firewall drop | Verify outbound UDP/TCP `7844` and TCP `443` are permitted; temporarily add `--protocol http2` to `cloudflared` args if UDP is impaired. |

## 4. Verify Recovery

```bash
# Public Console + security headers + VoP + Ledger + Reconciliation smoke suite
docker run --rm -v "$PWD/tests/smoke:/smoke:ro" \
  ghcr.io/orange-opensource/hurl:6.1.1 \
  --test --variable host=https://euroclear-instant.jasato.com /smoke/prod.hurl
```
