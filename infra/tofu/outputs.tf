output "server_ipv4" {
  description = "Public IPv4 address of the Hetzner k3s node (SSH only from admin_ssh_cidrs)."
  value       = module.hetzner_k3s.server_ipv4
}

output "server_ipv6" {
  description = "Public IPv6 address of the Hetzner k3s node."
  value       = module.hetzner_k3s.server_ipv6
}

output "hostnames" {
  description = "Single-level hostnames routed through the Cloudflare Tunnel."
  value       = module.cloudflare_edge.hostnames
}

output "tunnel_id" {
  description = "Cloudflare Zero Trust Tunnel UUID."
  value       = module.cloudflare_edge.tunnel_id
}

output "tunnel_token" {
  description = "Cloudflare Tunnel connector token stored in k8s secret (cloudflared)."
  value       = module.cloudflare_edge.tunnel_token
  sensitive   = true
}

output "ci_access_client_id" {
  description = "Cloudflare Access Service Token client ID for GitHub Actions k3s deployment."
  value       = module.cloudflare_edge.ci_access_client_id
  sensitive   = true
}

output "ci_access_client_secret" {
  description = "Cloudflare Access Service Token client secret for GitHub Actions k3s deployment."
  value       = module.cloudflare_edge.ci_access_client_secret
  sensitive   = true
}
