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
#   - mode = "secret_manager": creates (or references) Google Cloud Secret
#     Manager secret shells (<hub>-conduit-ca, <hub>-conduit-tls-hub,
#     <hub>-conduit-tls-relay, <hub>-conduit-peer) and grants per-secret
#     roles/secretmanager.secretAccessor:
#       * Hub GSA   -> ca, tls-hub, peer only
#       * Relay GSA -> ca, tls-relay, peer only
#     Operator populates secret versions out-of-band (or via CAS); Terraform
#     creates zero tls_*, random_password, kubernetes_secret_v1, or
#     google_secret_manager_secret_version resources (zero key bytes in state).

locals {
  tf_mode             = var.mode == "terraform"
  existing_mode       = var.mode == "existing_secret"
  sm_mode             = var.mode == "secret_manager"
  hub_tls_enabled     = local.tf_mode && var.enable_hop_tls
  relay_tls_enabled   = local.tf_mode && var.enable_hop_tls && var.enable_peer_secret
  peer_secret_enabled = local.tf_mode && var.enable_peer_secret

  sm_hop_tls_enabled   = local.sm_mode && var.enable_hop_tls
  sm_relay_tls_enabled = local.sm_mode && var.enable_hop_tls && var.enable_peer_secret
  sm_peer_enabled      = local.sm_mode && var.enable_peer_secret
  sm_create            = local.sm_mode && var.secret_manager != null ? coalesce(var.secret_manager.create_secrets, true) : false

  sm_project_id            = local.sm_mode ? try(trimspace(var.secret_manager.project_id), "") : ""
  sm_hub_sa_email          = local.sm_mode ? try(trimspace(var.secret_manager.hub_sa_email), "") : ""
  sm_relay_sa_email        = local.sm_mode ? try(trimspace(var.secret_manager.relay_sa_email), "") : ""
  sm_replication_locations = local.sm_mode ? coalesce(try(var.secret_manager.replication_locations, null), []) : []

  sm_ca_secret_id        = local.sm_mode ? coalesce(try(trimspace(var.secret_manager.ca_secret_id), null), "${var.hub_name}-conduit-ca") : "${var.hub_name}-conduit-ca"
  sm_hub_tls_secret_id   = local.sm_mode ? coalesce(try(trimspace(var.secret_manager.hub_tls_secret_id), null), "${var.hub_name}-conduit-tls-hub") : "${var.hub_name}-conduit-tls-hub"
  sm_relay_tls_secret_id = local.sm_mode ? coalesce(try(trimspace(var.secret_manager.relay_tls_secret_id), null), "${var.hub_name}-conduit-tls-relay") : "${var.hub_name}-conduit-tls-relay"
  sm_peer_secret_id      = local.sm_mode ? coalesce(try(trimspace(var.secret_manager.peer_secret_id), null), "${var.hub_name}-conduit-peer") : "${var.hub_name}-conduit-peer"

  sm_ca_version        = local.sm_mode ? coalesce(try(trimspace(var.secret_manager.ca_version), null), "latest") : "latest"
  sm_hub_tls_version   = local.sm_mode ? coalesce(try(trimspace(var.secret_manager.hub_tls_version), null), "latest") : "latest"
  sm_relay_tls_version = local.sm_mode ? coalesce(try(trimspace(var.secret_manager.relay_tls_version), null), "latest") : "latest"
  sm_peer_version      = local.sm_mode ? coalesce(try(trimspace(var.secret_manager.peer_version), null), "latest") : "latest"

  hub_tls_secret_name   = "${var.hub_name}-conduit-tls-hub"
  relay_tls_secret_name = "${var.hub_name}-conduit-tls-relay"
  peer_secret_name      = "${var.hub_name}-conduit-peer"
  peer_secret_key = (
    local.existing_mode && var.existing_secrets != null
    ? (var.existing_secrets.peer_secret_key != null ? trimspace(var.existing_secrets.peer_secret_key) : "SCION_SERVER_HUB_CONDUIT_PEERSECRET")
    : (
      local.sm_mode && var.secret_manager != null
      ? (var.secret_manager.peer_secret_key != null ? trimspace(var.secret_manager.peer_secret_key) : "SCION_SERVER_HUB_CONDUIT_PEERSECRET")
      : "SCION_SERVER_HUB_CONDUIT_PEERSECRET"
    )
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

# --- Secret Manager CSI mode (mode = "secret_manager") ---
# Secret shells only — no google_secret_manager_secret_version resources are
# created, so Terraform state never holds private key or peer secret bytes.

resource "google_secret_manager_secret" "ca" {
  count = local.sm_create && local.sm_hop_tls_enabled ? 1 : 0

  project   = local.sm_project_id
  secret_id = local.sm_ca_secret_id

  replication {
    dynamic "auto" {
      for_each = length(local.sm_replication_locations) == 0 ? [1] : []
      content {}
    }

    dynamic "user_managed" {
      for_each = length(local.sm_replication_locations) > 0 ? [1] : []
      content {
        dynamic "replicas" {
          for_each = local.sm_replication_locations
          content {
            location = replicas.value
          }
        }
      }
    }
  }
}

resource "google_secret_manager_secret" "hub_tls" {
  count = local.sm_create && local.sm_hop_tls_enabled ? 1 : 0

  project   = local.sm_project_id
  secret_id = local.sm_hub_tls_secret_id

  replication {
    dynamic "auto" {
      for_each = length(local.sm_replication_locations) == 0 ? [1] : []
      content {}
    }

    dynamic "user_managed" {
      for_each = length(local.sm_replication_locations) > 0 ? [1] : []
      content {
        dynamic "replicas" {
          for_each = local.sm_replication_locations
          content {
            location = replicas.value
          }
        }
      }
    }
  }
}

resource "google_secret_manager_secret" "relay_tls" {
  count = local.sm_create && local.sm_relay_tls_enabled ? 1 : 0

  project   = local.sm_project_id
  secret_id = local.sm_relay_tls_secret_id

  replication {
    dynamic "auto" {
      for_each = length(local.sm_replication_locations) == 0 ? [1] : []
      content {}
    }

    dynamic "user_managed" {
      for_each = length(local.sm_replication_locations) > 0 ? [1] : []
      content {
        dynamic "replicas" {
          for_each = local.sm_replication_locations
          content {
            location = replicas.value
          }
        }
      }
    }
  }
}

resource "google_secret_manager_secret" "peer" {
  count = local.sm_create && local.sm_peer_enabled ? 1 : 0

  project   = local.sm_project_id
  secret_id = local.sm_peer_secret_id

  replication {
    dynamic "auto" {
      for_each = length(local.sm_replication_locations) == 0 ? [1] : []
      content {}
    }

    dynamic "user_managed" {
      for_each = length(local.sm_replication_locations) > 0 ? [1] : []
      content {
        dynamic "replicas" {
          for_each = local.sm_replication_locations
          content {
            location = replicas.value
          }
        }
      }
    }
  }
}

# Per-secret least-privilege IAM:
#   Hub GSA   -> ca, tls-hub, peer only (never tls-relay)
#   Relay GSA -> ca, tls-relay, peer only (never tls-hub)

resource "google_secret_manager_secret_iam_member" "hub_reads_ca" {
  count = local.sm_hop_tls_enabled ? 1 : 0

  project   = local.sm_project_id
  secret_id = local.sm_create ? google_secret_manager_secret.ca[0].secret_id : local.sm_ca_secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${local.sm_hub_sa_email}"
}

resource "google_secret_manager_secret_iam_member" "hub_reads_hub_tls" {
  count = local.sm_hop_tls_enabled ? 1 : 0

  project   = local.sm_project_id
  secret_id = local.sm_create ? google_secret_manager_secret.hub_tls[0].secret_id : local.sm_hub_tls_secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${local.sm_hub_sa_email}"
}

resource "google_secret_manager_secret_iam_member" "hub_reads_peer" {
  count = local.sm_peer_enabled ? 1 : 0

  project   = local.sm_project_id
  secret_id = local.sm_create ? google_secret_manager_secret.peer[0].secret_id : local.sm_peer_secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${local.sm_hub_sa_email}"
}

resource "google_secret_manager_secret_iam_member" "relay_reads_ca" {
  count = local.sm_relay_tls_enabled ? 1 : 0

  project   = local.sm_project_id
  secret_id = local.sm_create ? google_secret_manager_secret.ca[0].secret_id : local.sm_ca_secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${local.sm_relay_sa_email}"
}

resource "google_secret_manager_secret_iam_member" "relay_reads_relay_tls" {
  count = local.sm_relay_tls_enabled ? 1 : 0

  project   = local.sm_project_id
  secret_id = local.sm_create ? google_secret_manager_secret.relay_tls[0].secret_id : local.sm_relay_tls_secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${local.sm_relay_sa_email}"
}

resource "google_secret_manager_secret_iam_member" "relay_reads_peer" {
  count = local.sm_peer_enabled ? 1 : 0

  project   = local.sm_project_id
  secret_id = local.sm_create ? google_secret_manager_secret.peer[0].secret_id : local.sm_peer_secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${local.sm_relay_sa_email}"
}
