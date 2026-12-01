variable "project_name" {
  description = "Short project identifier used as resource prefix."
  type        = string
}

variable "environment" {
  description = "Deployment environment label."
  type        = string
}

variable "location" {
  description = "Hetzner datacenter location (fsn1, nbg1, hel1)."
  type        = string
}

variable "server_type" {
  description = "Hetzner server type (e.g. ccx33)."
  type        = string
}

variable "ssh_public_key" {
  description = "SSH public key for the ops administrator."
  type        = string
  sensitive   = true
}

variable "admin_ssh_cidrs" {
  description = "Narrow CIDR allowlist allowed to reach SSH (22/tcp)."
  type        = list(string)

  validation {
    condition = (
      length(var.admin_ssh_cidrs) > 0 &&
      alltrue([
        for raw in var.admin_ssh_cidrs : (
          can(cidrhost(trimspace(raw), 0)) &&
          (
            strcontains(raw, ":")
            ? tonumber(split("/", trimspace(raw))[1]) >= 48
            : tonumber(split("/", trimspace(raw))[1]) >= 24
          )
        )
      ])
    )
    error_message = "admin_ssh_cidrs must contain valid narrow CIDRs (>= /24 IPv4 or >= /48 IPv6)."
  }
}

variable "k3s_version" {
  description = "Pinned k3s release version."
  type        = string

  validation {
    condition     = can(regex("^v[0-9]+\\.[0-9]+\\.[0-9]+\\+k3s[0-9]+$", var.k3s_version))
    error_message = "k3s_version must match vX.Y.Z+k3sN."
  }
}

variable "k8s_tls_san" {
  description = "Additional TLS SAN for kube-apiserver (Cloudflare Access TCP hostname)."
  type        = string
}

variable "enable_delete_protection" {
  description = "Protect the production Hetzner server against accidental deletion/rebuild."
  type        = bool
  default     = true
}
