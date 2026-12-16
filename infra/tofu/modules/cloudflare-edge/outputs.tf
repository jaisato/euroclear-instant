output "hostnames" {
  description = "Map of service names to single-level public/protected hostnames."
  value       = local.hostnames
}

output "tunnel_id" {
  description = "Cloudflare Tunnel UUID."
  value       = cloudflare_zero_trust_tunnel_cloudflared.cluster.id
}

output "tunnel_token" {
  description = "Cloudflare Tunnel connector token."
  value       = data.cloudflare_zero_trust_tunnel_cloudflared_token.cluster.token
  sensitive   = true
}

output "ci_access_client_id" {
  description = "Service token Client ID for CI deployment access to k3s."
  value       = cloudflare_zero_trust_access_service_token.ci_deployer.client_id
  sensitive   = true
}

output "ci_access_client_secret" {
  description = "Service token Client Secret for CI deployment access to k3s."
  value       = cloudflare_zero_trust_access_service_token.ci_deployer.client_secret
  sensitive   = true
}
