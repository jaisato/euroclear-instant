locals {
  common_labels = {
    project     = var.project_name
    environment = var.environment
    managed_by  = "opentofu"
  }
}

resource "hcloud_ssh_key" "admin" {
  name       = "${var.project_name}-${var.environment}-admin"
  public_key = var.ssh_public_key
  labels     = local.common_labels
}

resource "hcloud_firewall" "k3s_node" {
  name   = "${var.project_name}-${var.environment}-fw"
  labels = local.common_labels

  # Only SSH from explicitly allowed admin CIDRs. All HTTP/TCP ingress enters
  # through the outbound-only Cloudflare Zero Trust Tunnel.
  rule {
    description = "Admin SSH access"
    direction   = "in"
    protocol    = "tcp"
    port        = "22"
    source_ips  = var.admin_ssh_cidrs
  }

  rule {
    description = "Allow outbound TCP (Cloudflare Tunnel, GHCR, S3 backups, apt updates)"
    direction   = "out"
    protocol    = "tcp"
    port        = "1-65535"
    destination_ips = [
      "0.0.0.0/0",
      "::/0",
    ]
  }

  rule {
    description = "Allow outbound UDP (DNS, QUIC Cloudflare Tunnel, NTP)"
    direction   = "out"
    protocol    = "udp"
    port        = "1-65535"
    destination_ips = [
      "0.0.0.0/0",
      "::/0",
    ]
  }

  rule {
    description = "Allow outbound ICMP"
    direction   = "out"
    protocol    = "icmp"
    destination_ips = [
      "0.0.0.0/0",
      "::/0",
    ]
  }
}

resource "hcloud_server" "k3s" {
  name        = "${var.project_name}-${var.environment}-k3s"
  server_type = var.server_type
  image       = "ubuntu-24.04"
  location    = var.location
  ssh_keys    = [hcloud_ssh_key.admin.id]
  firewall_ids = [
    hcloud_firewall.k3s_node.id,
  ]
  backups            = false
  delete_protection  = var.enable_delete_protection
  rebuild_protection = var.enable_delete_protection
  labels             = local.common_labels

  public_net {
    ipv4_enabled = true
    ipv6_enabled = true
  }

  user_data = templatefile("${path.module}/templates/cloud-init.yaml.tftpl", {
    ssh_public_key = var.ssh_public_key
    k3s_version    = var.k3s_version
    k8s_tls_san    = var.k8s_tls_san
  })

  lifecycle {
    ignore_changes = [user_data]
  }
}
