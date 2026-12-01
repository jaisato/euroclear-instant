locals {
  k8s_hostname = "${var.project_name}-k8s.${var.root_domain}"
}

module "hetzner_k3s" {
  source = "./modules/hetzner-k3s"

  project_name    = var.project_name
  environment     = var.environment
  location        = var.hetzner_location
  server_type     = var.server_type
  ssh_public_key  = var.ssh_public_key
  admin_ssh_cidrs = var.admin_ssh_cidrs
  k3s_version     = var.k3s_version
  k8s_tls_san     = local.k8s_hostname
}

module "cloudflare_edge" {
  source = "./modules/cloudflare-edge"

  project_name          = var.project_name
  environment           = var.environment
  cloudflare_account_id = var.cloudflare_account_id
  cloudflare_zone_id    = var.cloudflare_zone_id
  root_domain           = var.root_domain
  access_allowed_emails = var.access_allowed_emails
  waf_requests_per_10s  = var.waf_requests_per_10s
}
