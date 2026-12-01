variable "project_name" {
  description = "Short project identifier used as hostname and resource prefix."
  type        = string
  default     = "euroclear-instant"

  validation {
    condition     = can(regex("^[a-z0-9-]+$", var.project_name))
    error_message = "project_name must contain only lowercase letters, digits, and hyphens."
  }
}

variable "environment" {
  description = "Target deployment environment."
  type        = string
  default     = "production"

  validation {
    condition     = contains(["production", "staging"], var.environment)
    error_message = "environment must be production or staging."
  }
}

variable "state_passphrase" {
  description = "Passphrase for OpenTofu native AES-GCM state and plan encryption (supply via TF_VAR_state_passphrase)."
  type        = string
  sensitive   = true

  validation {
    condition     = length(var.state_passphrase) >= 32
    error_message = "state_passphrase must be at least 32 characters long."
  }
}

variable "hcloud_token" {
  description = "Hetzner Cloud API token (supply via TF_VAR_hcloud_token)."
  type        = string
  sensitive   = true
}

variable "hetzner_location" {
  description = "Hetzner Cloud datacenter location."
  type        = string
  default     = "fsn1"

  validation {
    condition     = contains(["fsn1", "nbg1", "hel1"], var.hetzner_location)
    error_message = "hetzner_location must be one of fsn1, nbg1, or hel1."
  }
}

variable "server_type" {
  description = "Hetzner Cloud server type (default CCX33: 8 dedicated vCPU / 32 GB RAM)."
  type        = string
  default     = "ccx33"
}

variable "ssh_public_key" {
  description = "SSH public key authorised for the non-root ops administrator."
  type        = string
  sensitive   = true
}

variable "admin_ssh_cidrs" {
  description = "CIDR allowlist permitted to connect to SSH (22/tcp). Never use 0.0.0.0/0 or ::/0."
  type        = list(string)

  validation {
    condition = (
      length(var.admin_ssh_cidrs) > 0 &&
      alltrue([
        for cidr in var.admin_ssh_cidrs :
        can(cidrhost(cidr, 0)) && cidr != "0.0.0.0/0" && cidr != "::/0"
      ])
    )
    error_message = "admin_ssh_cidrs must contain one or more valid non-world-open CIDRs."
  }
}

variable "k3s_version" {
  description = "Pinned k3s release version installed by cloud-init."
  type        = string
  default     = "v1.32.3+k3s1"
}

variable "cloudflare_api_token" {
  description = "Cloudflare API token with Tunnel, DNS, Access, and WAF edit permissions."
  type        = string
  sensitive   = true
}

variable "cloudflare_account_id" {
  description = "Cloudflare Account ID owning the Zero Trust Tunnel and Access apps."
  type        = string
}

variable "cloudflare_zone_id" {
  description = "Cloudflare Zone ID for root_domain."
  type        = string
}

variable "root_domain" {
  description = "Base apex domain covered by Cloudflare Universal SSL (*.root_domain)."
  type        = string
  default     = "jasato.com"
}

variable "access_allowed_emails" {
  description = "Email addresses allowed to sign in to Grafana, Temporal UI, and Redpanda Console via Cloudflare Access."
  type        = list(string)
  default     = ["jairosarabia@gmail.com"]

  validation {
    condition     = length(var.access_allowed_emails) > 0
    error_message = "access_allowed_emails must contain at least one authorised email address."
  }
}

variable "waf_requests_per_10s" {
  description = "Maximum requests per 10-second window per client IP on the public console hostname."
  type        = number
  default     = 60

  validation {
    condition     = var.waf_requests_per_10s >= 10 && var.waf_requests_per_10s <= 1000
    error_message = "waf_requests_per_10s must be between 10 and 1000."
  }
}
