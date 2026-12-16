locals {
  # Single-level hostnames stay within Cloudflare's free Universal SSL (*.jasato.com).
  hostnames = {
    console  = "${var.project_name}.${var.root_domain}"
    grafana  = "${var.project_name}-grafana.${var.root_domain}"
    temporal = "${var.project_name}-temporal.${var.root_domain}"
    redpanda = "${var.project_name}-redpanda.${var.root_domain}"
    k8s      = "${var.project_name}-k8s.${var.root_domain}"
  }

  protected_uis = {
    grafana = {
      name   = "EuroClear Instant — Grafana"
      domain = local.hostnames.grafana
    }
    temporal = {
      name   = "EuroClear Instant — Temporal UI"
      domain = local.hostnames.temporal
    }
    redpanda = {
      name   = "EuroClear Instant — Redpanda Console"
      domain = local.hostnames.redpanda
    }
  }

  traefik_origin = var.traefik_origin
}

resource "random_id" "tunnel_secret" {
  byte_length = 32
}

resource "cloudflare_zero_trust_tunnel_cloudflared" "cluster" {
  account_id    = var.cloudflare_account_id
  name          = "${var.project_name}-${var.environment}"
  tunnel_secret = random_id.tunnel_secret.b64_std
  config_src    = "cloudflare"
}

data "cloudflare_zero_trust_tunnel_cloudflared_token" "cluster" {
  account_id = var.cloudflare_account_id
  tunnel_id  = cloudflare_zero_trust_tunnel_cloudflared.cluster.id
}

resource "cloudflare_zero_trust_tunnel_cloudflared_config" "cluster" {
  account_id = var.cloudflare_account_id
  tunnel_id  = cloudflare_zero_trust_tunnel_cloudflared.cluster.id

  config = {
    ingress = [
      {
        hostname = local.hostnames.console
        service  = local.traefik_origin
      },
      {
        hostname = local.hostnames.grafana
        service  = local.traefik_origin
      },
      {
        hostname = local.hostnames.temporal
        service  = local.traefik_origin
      },
      {
        hostname = local.hostnames.redpanda
        service  = local.traefik_origin
      },
      {
        hostname = local.hostnames.k8s
        service  = "tcp://kubernetes.default.svc.cluster.local:443"
      },
      {
        service = "http_status:404"
      },
    ]
  }
}

resource "cloudflare_dns_record" "tunnel_cname" {
  for_each = local.hostnames

  zone_id = var.cloudflare_zone_id
  name    = each.value
  type    = "CNAME"
  content = "${cloudflare_zero_trust_tunnel_cloudflared.cluster.id}.cfargotunnel.com"
  proxied = true
  ttl     = 1
  comment = "Managed by OpenTofu (${var.project_name}/${var.environment})"
}

# Operational UIs behind Cloudflare Access (human email allowlist).
resource "cloudflare_zero_trust_access_policy" "ops_ui_allow" {
  account_id = var.cloudflare_account_id
  name       = "${var.project_name}-${var.environment}: Allow authorised operators"
  decision   = "allow"

  include = [
    for email in var.access_allowed_emails : {
      email = {
        email = email
      }
    }
  ]
}

resource "cloudflare_zero_trust_access_application" "ops_ui" {
  for_each = local.protected_uis

  account_id                = var.cloudflare_account_id
  name                      = each.value.name
  domain                    = each.value.domain
  type                      = "self_hosted"
  session_duration          = "8h"
  auto_redirect_to_identity = false

  policies = [
    {
      id         = cloudflare_zero_trust_access_policy.ops_ui_allow.id
      precedence = 1
    }
  ]
}

# Kubernetes API exposed exclusively via Cloudflare Access TCP + CI Service Token.
resource "cloudflare_zero_trust_access_service_token" "ci_deployer" {
  account_id = var.cloudflare_account_id
  name       = "${var.project_name}-${var.environment}-ci-deployer"
  duration   = "8760h"
}

resource "cloudflare_zero_trust_access_policy" "k8s_api_ci_only" {
  account_id = var.cloudflare_account_id
  name       = "${var.project_name}-${var.environment}: Allow GitHub Actions service token only"
  decision   = "non_identity"

  include = [
    {
      service_token = {
        token_id = cloudflare_zero_trust_access_service_token.ci_deployer.id
      }
    }
  ]
}

resource "cloudflare_zero_trust_access_application" "k8s_api" {
  account_id           = var.cloudflare_account_id
  name                 = "EuroClear Instant — k3s API (CI)"
  domain               = local.hostnames.k8s
  type                 = "self_hosted"
  session_duration     = "1h"
  app_launcher_visible = false

  policies = [
    {
      id         = cloudflare_zero_trust_access_policy.k8s_api_ci_only.id
      precedence = 1
    }
  ]
}

# Edge WAF rate limiting for the public console & simulator API.
resource "cloudflare_ruleset" "waf_rate_limit" {
  zone_id     = var.cloudflare_zone_id
  name        = "${var.project_name}-${var.environment}-rate-limit"
  description = "Protect public SEPA Instant simulator from request floods."
  kind        = "zone"
  phase       = "http_ratelimit"

  rules = [
    {
      action      = "block"
      description = "Rate-limit API requests to ${local.hostnames.console}"
      enabled     = true
      expression  = "(http.host eq \"${local.hostnames.console}\" and starts_with(http.request.uri.path, \"/api/\"))"

      ratelimit = {
        characteristics     = ["cf.colo.id", "ip.src"]
        period              = 10
        requests_per_period = var.waf_requests_per_10s
        mitigation_timeout  = 10
      }
    }
  ]
}
