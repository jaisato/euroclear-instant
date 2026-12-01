# EuroClear Instant — OpenTofu Infrastructure

Provisions the dedicated single-node **Hetzner Cloud CCX33** (k3s) host and the
**Cloudflare Zero Trust Tunnel, DNS, Access, and WAF** edge for `euroclear-instant.jasato.com`.

## Architecture Guarantees
- **Zero public application ports:** Hetzner Firewall allows **only** `22/tcp` from explicit `admin_ssh_cidrs` (world-open CIDRs are rejected at validation time). All HTTP/TCP ingress enters exclusively through the outbound-only `cloudflared` tunnel.
- **Single-level Universal SSL hostnames:**
  - `euroclear-instant.jasato.com` (public console + `/api/*`, rate-limited at Cloudflare WAF + Traefik)
  - `euroclear-instant-grafana.jasato.com` (Cloudflare Access email policy)
  - `euroclear-instant-temporal.jasato.com` (Cloudflare Access email policy)
  - `euroclear-instant-redpanda.jasato.com` (Cloudflare Access email policy)
  - `euroclear-instant-k8s.jasato.com` (TCP Kubernetes API, Cloudflare Access **Service Token** only for CI)
- **Encrypted remote state:** Stored in Hetzner Object Storage (S3-compatible) with OpenTofu native AES-256-GCM state & plan encryption.

## Usage

```bash
export AWS_ACCESS_KEY_ID="<hetzner-s3-access-key>"
export AWS_SECRET_ACCESS_KEY="<hetzner-s3-secret-key>"
export TF_VAR_state_passphrase="<min-32-char-passphrase>"
export TF_VAR_hcloud_token="<hetzner-token>"
export TF_VAR_cloudflare_api_token="<cloudflare-token>"
export TF_VAR_cloudflare_account_id="<account-id>"
export TF_VAR_cloudflare_zone_id="<zone-id>"
export TF_VAR_ssh_public_key="$(cat ~/.ssh/id_ed25519.pub)"

cd infra/tofu
tofu init \
  -backend-config="bucket=euroclear-instant-tfstate" \
  -backend-config='endpoints={s3="https://fsn1.your-objectstorage.com"}'
tofu plan
# Review the plan carefully before applying:
tofu apply
```
