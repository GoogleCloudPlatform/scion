# Conduit internal hop PKI & shared HMAC peer secret.
#
# Supported modes:
#   - mode = "terraform" (default): provisions:
#       * A per-hub ECDSA P-256 CA (10y validity, 90d early renewal).
#       * Two separate ECDSA P-256 leaf certificates (1y validity, 60d early renewal):
#           - <hub>-conduit-tls-hub   (Hub pods, always when enable_hop_tls)
#           - <hub>-conduit-tls-relay (Relay pods, when enable_peer_secret)
#         Separate keys limit blast radius if one workload is compromised.
#       * A 48-character shared HMAC peer secret (<hub>-conduit-peer) with an
#         optional rotation keeper and a plan-time-known checksum of the rotation
#         token (never the secret bytes).
#   - mode = "existing_secret": operator supplies pre-existing Kubernetes Secret
#     names via var.existing_secrets (and optional var.peer_secret_rotation for
#     pod rollouts); Terraform creates zero tls_*, random_password, or
#     kubernetes_secret_v1 resources.

locals {
  tf_mode             = var.mode == "terraform"
  existing_mode       = var.mode == "existing_secret"
  hub_tls_enabled     = local.tf_mode && var.enable_hop_tls
  relay_tls_enabled   = local.tf_mode && var.enable_hop_tls && var.enable_peer_secret
  peer_secret_enabled = local.tf_mode && var.enable_peer_secret

  hub_tls_secret_name   = "${var.hub_name}-conduit-tls-hub"
  relay_tls_secret_name = "${var.hub_name}-conduit-tls-relay"
  peer_secret_name      = "${var.hub_name}-conduit-peer"
  peer_secret_key = (
    local.existing_mode && var.existing_secrets != null
    ? (var.existing_secrets.peer_secret_key != null ? trimspace(var.existing_secrets.peer_secret_key) : "SCION_SERVER_HUB_CONDUIT_PEERSECRET")
    : "SCION_SERVER_HUB_CONDUIT_PEERSECRET"
  )

  # Plan-time-known hash of the rotation token (never hashes secret bytes).
  peer_secret_checksum = sha256(coalesce(var.peer_secret_rotation, "v0"))

  leaf_dns_names = local.hub_tls_enabled ? [
    var.server_name,
    "${var.server_name}.cluster.local",
  ] : []
}

# --- Per-hub CA ---

resource "tls_private_key" "ca" {
  count = local.hub_tls_enabled ? 1 : 0

  algorithm   = "ECDSA"
  ecdsa_curve = "P256"
}

resource "tls_self_signed_cert" "ca" {
  count = local.hub_tls_enabled ? 1 : 0

  private_key_pem   = tls_private_key.ca[0].private_key_pem
  is_ca_certificate = true

  subject {
    common_name = "${var.hub_name}-conduit-ca"
  }

  validity_period_hours = 87600 # 10 years
  early_renewal_hours   = 2160  # 90 days

  allowed_uses = [
    "cert_signing",
    "crl_signing",
  ]
}

# --- Hub leaf certificate ---

resource "tls_private_key" "hub_leaf" {
  count = local.hub_tls_enabled ? 1 : 0

  algorithm   = "ECDSA"
  ecdsa_curve = "P256"
}

resource "tls_cert_request" "hub_leaf" {
  count = local.hub_tls_enabled ? 1 : 0

  private_key_pem = tls_private_key.hub_leaf[0].private_key_pem

  subject {
    common_name = var.server_name
  }

  dns_names = local.leaf_dns_names
}

resource "tls_locally_signed_cert" "hub_leaf" {
  count = local.hub_tls_enabled ? 1 : 0

  cert_request_pem   = tls_cert_request.hub_leaf[0].cert_request_pem
  ca_private_key_pem = tls_private_key.ca[0].private_key_pem
  ca_cert_pem        = tls_self_signed_cert.ca[0].cert_pem

  validity_period_hours = 8760 # 1 year
  early_renewal_hours   = 1440 # 60 days

  allowed_uses = [
    "key_encipherment",
    "digital_signature",
    "server_auth",
    "client_auth",
  ]
}

resource "kubernetes_secret_v1" "hub_tls" {
  count = local.hub_tls_enabled ? 1 : 0

  metadata {
    name      = local.hub_tls_secret_name
    namespace = var.namespace
  }

  data = {
    "tls.crt" = tls_locally_signed_cert.hub_leaf[0].cert_pem
    "tls.key" = tls_private_key.hub_leaf[0].private_key_pem
    "ca.crt"  = tls_self_signed_cert.ca[0].cert_pem
  }

  type = "kubernetes.io/tls"
}

# --- Relay leaf certificate (distinct private key) ---

resource "tls_private_key" "relay_leaf" {
  count = local.relay_tls_enabled ? 1 : 0

  algorithm   = "ECDSA"
  ecdsa_curve = "P256"
}

resource "tls_cert_request" "relay_leaf" {
  count = local.relay_tls_enabled ? 1 : 0

  private_key_pem = tls_private_key.relay_leaf[0].private_key_pem

  subject {
    common_name = var.server_name
  }

  dns_names = local.leaf_dns_names
}

resource "tls_locally_signed_cert" "relay_leaf" {
  count = local.relay_tls_enabled ? 1 : 0

  cert_request_pem   = tls_cert_request.relay_leaf[0].cert_request_pem
  ca_private_key_pem = tls_private_key.ca[0].private_key_pem
  ca_cert_pem        = tls_self_signed_cert.ca[0].cert_pem

  validity_period_hours = 8760 # 1 year
  early_renewal_hours   = 1440 # 60 days

  allowed_uses = [
    "key_encipherment",
    "digital_signature",
    "server_auth",
    "client_auth",
  ]
}

resource "kubernetes_secret_v1" "relay_tls" {
  count = local.relay_tls_enabled ? 1 : 0

  metadata {
    name      = local.relay_tls_secret_name
    namespace = var.namespace
  }

  data = {
    "tls.crt" = tls_locally_signed_cert.relay_leaf[0].cert_pem
    "tls.key" = tls_private_key.relay_leaf[0].private_key_pem
    "ca.crt"  = tls_self_signed_cert.ca[0].cert_pem
  }

  type = "kubernetes.io/tls"
}

# --- Shared HMAC peer secret ---

resource "random_password" "peer" {
  count = local.peer_secret_enabled ? 1 : 0

  length  = 48
  special = false
  keepers = var.peer_secret_rotation == "" ? null : {
    rotation = var.peer_secret_rotation
  }
}

resource "kubernetes_secret_v1" "peer" {
  count = local.peer_secret_enabled ? 1 : 0

  metadata {
    name      = local.peer_secret_name
    namespace = var.namespace
  }

  data = {
    (local.peer_secret_key) = random_password.peer[0].result
  }

  type = "Opaque"
}

# Leaf expiry monitoring: Terraform 1.9.8 rejects check block assertions whose
# condition depends on an unknown-at-plan-time attribute such as
# tls_locally_signed_cert.*.validity_end_time on a fresh hub's first plan
# ("Check block assertion known after apply", even inside try()/can()).
# Automatic 60-day renewal is handled via early_renewal_hours = 1440 on both
# leaf resources, and output "leaf_expiry_times" exposes validity_end_time for
# external monitoring (design.md §3.5).
