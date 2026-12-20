# The hub's front door: a Terraform-owned global external Application Load
# Balancer with IAP, in front of standalone zonal NEGs that the GKE NEG
# controller creates for the hub's pods.
#
#   Internet -> forwarding rule :443 -> target HTTPS proxy (managed cert)
#            -> URL map -> backend service (IAP, timeout_sec 86400)
#            -> zonal NEGs -> hub pod IP:port
#
# The LB lives here, not in a GKE Ingress or Gateway, so that the 24h backend
# timeout (WebSocket lifetime) and IAP stay under Terraform's control.
#
# No DNS resources: DNS is external. The managed certificate stays
# PROVISIONING until a human adds the A record from the dns_record output,
# and nothing in this module waits for that.
#
# All IAM is additive *_iam_member.

locals {
  prefix = "${var.name}-hub"

  # Google's documented source ranges for health checks and for the global
  # external ALB's proxies reaching NEG endpoints.
  health_check_source_ranges = ["35.191.0.0/16", "130.211.0.0/22"]

  public_ingress_enabled = var.public_ingress_hostname != ""
  cert_domains           = compact(distinct([var.hostname, var.public_ingress_hostname]))

  # The certificate's name carries a hash of its domains, so a hostname or
  # public_ingress_hostname change creates the new certificate before the old
  # one is removed (the target proxy still references the old one until it is
  # updated). When public_ingress_hostname is empty, join(",", local.cert_domains)
  # equals var.hostname, preserving the existing certificate name unchanged.
  cert_name = "${local.prefix}-${substr(sha256(join(",", local.cert_domains)), 0, 8)}"
}

# --- Address ---
#
# The IP is the one value a human copies into DNS by hand. Losing it means a
# new IP and a DNS change, and the certificate drops back to PROVISIONING
# until the record catches up. prevent_destroy makes `terraform destroy` of
# this hub fail on purpose; remove it deliberately to retire the hub.
resource "google_compute_global_address" "this" {
  project = var.project_id
  name    = "${local.prefix}-ip"

  lifecycle {
    prevent_destroy = true
  }
}

resource "google_compute_managed_ssl_certificate" "this" {
  project = var.project_id
  name    = local.cert_name

  managed {
    domains = local.cert_domains
  }

  lifecycle {
    create_before_destroy = true
  }
}

# --- Backends ---

# Standalone NEGs created by the GKE NEG controller from hub-gke's annotated
# Service, one per zone with the same name. var.neg_name is unknown until
# that Service exists, so on a fresh hub these reads happen during apply,
# after the Service is created. If the controller has not finished creating
# a NEG by then, the read fails with a not-found error. That race is
# deliberately NOT papered over with a sleep in this module: re-running the
# apply succeeds once the NEGs exist (the CD wrapper in
# deploy/cd/scripts/terraform-apply-hub-gke.sh performs a bounded plan/apply
# retry for this error). See the README.
#
# Building the NEG IDs statically from var.neg_zones would not remove that
# race: the backend-service API rejects a backend group that does not exist
# yet, so the failure would only move from this read to the backend-service
# create. Reading the NEGs also proves they exist in the expected zones
# (asserted by configurations/hub-gke's plan test).
data "google_compute_network_endpoint_group" "this" {
  for_each = toset(var.neg_zones)

  project = var.project_id
  zone    = each.value
  name    = var.neg_name
}

# Probes the pods directly (NEG endpoints are pod IP:port), on the hub's
# readiness endpoint, the same one the chart's readiness probe uses. Health
# checks are not subject to IAP.
resource "google_compute_health_check" "this" {
  project = var.project_id
  name    = "${local.prefix}-hc"

  check_interval_sec  = 10
  timeout_sec         = 5
  healthy_threshold   = 1
  unhealthy_threshold = 3

  http_health_check {
    port         = var.port
    request_path = "/readyz"
  }

  log_config {
    enable = false
  }
}

# Optional per-hub health-check firewall rule (off by default: shared-infra
# owns one <prefix>-allow-lb-hc rule for all GKE hubs on the cluster).
# Preserves an existing per-hub rule in state without destroy-then-create if
# an operator temporarily sets create_health_check_firewall = true before
# migrating to shared-infra's rule.
moved {
  from = google_compute_firewall.health_check
  to   = google_compute_firewall.health_check[0]
}

resource "google_compute_firewall" "health_check" {
  count = var.create_health_check_firewall ? 1 : 0

  project   = var.project_id
  name      = "${local.prefix}-allow-lb-hc"
  network   = var.network
  direction = "INGRESS"

  source_ranges = local.health_check_source_ranges
  # Valid on INGRESS: https://docs.cloud.google.com/firewall/docs/firewalls ("Destinations for ingress rules").
  destination_ranges = [var.pod_cidr]

  allow {
    protocol = "tcp"
    ports    = [tostring(var.port)]
  }
}

resource "google_compute_backend_service" "this" {
  project               = var.project_id
  name                  = "${local.prefix}-backend"
  load_balancing_scheme = "EXTERNAL_MANAGED"
  protocol              = "HTTP"
  timeout_sec           = var.backend_timeout_sec
  health_checks         = [google_compute_health_check.this.id]

  dynamic "backend" {
    for_each = data.google_compute_network_endpoint_group.this
    content {
      group                 = backend.value.id
      balancing_mode        = "RATE"
      max_rate_per_endpoint = var.max_rate_per_endpoint
    }
  }

  # IAP with the project's Google-managed OAuth client: no oauth2_client_id
  # and no secret. Terraform creates no OAuth client and reads no secret.
  iap {
    enabled = true
  }

  log_config {
    enable = true
  }
}

# Optional non-IAP backend service for public_ingress_hostname. Targets the
# same Hub NEG (:8080) and health check with IAP explicitly disabled and no
# IAP IAM bindings; the Hub's host-role guard confines traffic on this host
# to allowlisted webhook, OIDC, and health endpoints.
resource "google_compute_backend_service" "public_ingress" {
  count = local.public_ingress_enabled ? 1 : 0

  project               = var.project_id
  name                  = "${local.prefix}-public-ingress-backend"
  load_balancing_scheme = "EXTERNAL_MANAGED"
  protocol              = "HTTP"
  timeout_sec           = var.backend_timeout_sec
  health_checks         = [google_compute_health_check.this.id]

  dynamic "backend" {
    for_each = data.google_compute_network_endpoint_group.this
    content {
      group                 = backend.value.id
      balancing_mode        = "RATE"
      max_rate_per_endpoint = var.max_rate_per_endpoint
    }
  }

  iap {
    enabled = false
  }

  log_config {
    enable = true
  }
}

# --- Frontend ---

resource "google_compute_url_map" "https" {
  project         = var.project_id
  name            = "${local.prefix}-urlmap"
  default_service = google_compute_backend_service.this.id

  dynamic "host_rule" {
    for_each = local.public_ingress_enabled ? [var.public_ingress_hostname] : []
    content {
      hosts        = [host_rule.value]
      path_matcher = "public-ingress"
    }
  }

  dynamic "path_matcher" {
    for_each = local.public_ingress_enabled ? [var.public_ingress_hostname] : []
    content {
      name            = "public-ingress"
      default_service = google_compute_backend_service.public_ingress[0].id

      default_route_action {
        url_rewrite {
          host_rewrite = path_matcher.value
        }
      }
    }
  }
}

resource "google_compute_target_https_proxy" "this" {
  project          = var.project_id
  name             = "${local.prefix}-https-proxy"
  url_map          = google_compute_url_map.https.id
  ssl_certificates = [google_compute_managed_ssl_certificate.this.id]
}

resource "google_compute_global_forwarding_rule" "https" {
  project               = var.project_id
  name                  = "${local.prefix}-https"
  load_balancing_scheme = "EXTERNAL_MANAGED"
  ip_protocol           = "TCP"
  ip_address            = google_compute_global_address.this.id
  port_range            = "443"
  target                = google_compute_target_https_proxy.this.id
}

resource "google_compute_url_map" "http_redirect" {
  count = var.enable_http_redirect ? 1 : 0

  project = var.project_id
  name    = "${local.prefix}-http-redirect"

  default_url_redirect {
    https_redirect         = true
    redirect_response_code = "MOVED_PERMANENTLY_DEFAULT"
    strip_query            = false
  }
}

resource "google_compute_target_http_proxy" "http_redirect" {
  count = var.enable_http_redirect ? 1 : 0

  project = var.project_id
  name    = "${local.prefix}-http-proxy"
  url_map = one(google_compute_url_map.http_redirect[*].id)
}

resource "google_compute_global_forwarding_rule" "http_redirect" {
  count = var.enable_http_redirect ? 1 : 0

  project               = var.project_id
  name                  = "${local.prefix}-http"
  load_balancing_scheme = "EXTERNAL_MANAGED"
  ip_protocol           = "TCP"
  ip_address            = google_compute_global_address.this.id
  port_range            = "80"
  target                = one(google_compute_target_http_proxy.http_redirect[*].id)
}

# --- IAP access ---
#
# Scoped to this hub's backend service only, never project-wide
# roles/iap.httpsResourceAccessor, which would reach every IAP-protected
# resource in the project, including other hubs.
resource "google_iap_web_backend_service_iam_member" "members" {
  for_each = toset(var.iap_members)

  project             = var.project_id
  web_backend_service = google_compute_backend_service.this.name
  role                = "roles/iap.httpsResourceAccessor"
  member              = each.value
}

resource "google_iap_web_backend_service_iam_member" "transport" {
  project             = var.project_id
  web_backend_service = google_compute_backend_service.this.name
  role                = "roles/iap.httpsResourceAccessor"
  member              = "serviceAccount:${var.transport_sa_email}"
}
