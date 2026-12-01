output "server_id" {
  description = "Hetzner Cloud server ID."
  value       = hcloud_server.k3s.id
}

output "server_ipv4" {
  description = "Public IPv4 address of the k3s node."
  value       = hcloud_server.k3s.ipv4_address
}

output "server_ipv6" {
  description = "Public IPv6 address of the k3s node."
  value       = hcloud_server.k3s.ipv6_address
}

output "firewall_id" {
  description = "Hetzner Firewall ID attached to the server."
  value       = hcloud_firewall.k3s_node.id
}
