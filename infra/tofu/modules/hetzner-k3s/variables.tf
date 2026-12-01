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
  description = "CIDR allowlist allowed to reach SSH (22/tcp)."
  type        = list(string)
}

variable "k3s_version" {
  description = "Pinned k3s release version."
  type        = string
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
