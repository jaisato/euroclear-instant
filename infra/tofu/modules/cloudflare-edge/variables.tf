variable "project_name" {
  description = "Short project identifier used as single-level subdomain prefix."
  type        = string
}

variable "environment" {
  description = "Deployment environment name."
  type        = string
}

variable "cloudflare_account_id" {
  description = "Cloudflare Account ID."
  type        = string
}

variable "cloudflare_zone_id" {
  description = "Cloudflare Zone ID for root_domain."
  type        = string
}

variable "root_domain" {
  description = "Apex domain covered by Cloudflare Universal SSL (*.root_domain)."
  type        = string
}

variable "access_allowed_emails" {
  description = "Email allowlist for Cloudflare Access operational UIs."
  type        = list(string)
}

variable "waf_requests_per_10s" {
  description = "Per-IP API rate limit per 10 seconds on the public console hostname."
  type        = number
}

variable "traefik_origin" {
  description = "In-cluster Traefik ClusterIP HTTP endpoint reached by cloudflared."
  type        = string
  default     = "http://traefik.traefik.svc.cluster.local:80"
}
