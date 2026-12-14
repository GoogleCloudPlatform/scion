output "hub_tls_secret_name" {
  description = "Name of the Kubernetes Secret holding the Hub leaf TLS cert and key (and CA bundle when ca_secret_name is null), or null when hop TLS is disabled."
  value = (
    local.hub_tls_enabled
    ? kubernetes_secret_v1.hub_tls[0].metadata[0].name
    : (
      local.existing_mode && var.enable_hop_tls
      ? trimspace(var.existing_secrets.hub_tls_secret)
      : null
    )
  )
}

output "relay_tls_secret_name" {
  description = "Name of the Kubernetes Secret holding the Relay leaf TLS cert and key (and CA bundle when ca_secret_name is null), or null when external relay is disabled."
  value = (
    local.relay_tls_enabled
    ? kubernetes_secret_v1.relay_tls[0].metadata[0].name
    : (
      local.existing_mode && var.enable_hop_tls && var.enable_peer_secret
      ? trimspace(var.existing_secrets.relay_tls_secret)
      : null
    )
  )
}

output "ca_secret_name" {
  description = "Optional separate Kubernetes Secret holding the CA bundle (ca.crt) in existing_secret mode, or null when ca.crt is bundled inside the leaf TLS Secrets."
  value = (
    local.existing_mode && var.enable_hop_tls && var.existing_secrets != null
    ? (var.existing_secrets.ca_secret != null ? trimspace(var.existing_secrets.ca_secret) : null)
    : null
  )
}

output "peer_secret_name" {
  description = "Name of the Kubernetes Secret holding the shared HMAC relay-peer secret (including the namespace-local Secret projected by CSI secretObjects in secret_manager mode), or null when external relay is disabled."
  value = (
    local.peer_secret_enabled
    ? kubernetes_secret_v1.peer[0].metadata[0].name
    : (
      local.existing_mode && var.enable_peer_secret
      ? trimspace(var.existing_secrets.peer_secret)
      : (
        local.sm_peer_enabled
        ? local.peer_secret_name
        : null
      )
    )
  )
}

output "peer_secret_key" {
  description = "Key inside peer_secret_name holding the HMAC peer secret."
  value       = local.peer_secret_key
}

output "peer_secret_checksum" {
  description = "Plan-time-known SHA-256 hash of peer_secret_rotation (or \"v0\" when unset), never derived from secret bytes. Placed on Hub and Relay pod annotations to roll pods on rotation."
  value       = var.enable_peer_secret ? local.peer_secret_checksum : null
}

output "server_name" {
  description = "DNS SAN verified in Hub and Relay peer certificates, or null when hop TLS is disabled."
  value       = var.enable_hop_tls ? var.server_name : null
}

output "hub_leaf_dns_names" {
  description = "DNS SANs on the Hub leaf CSR (empty list when hop TLS is disabled)."
  value       = local.hub_tls_enabled ? tls_cert_request.hub_leaf[0].dns_names : []
}

output "relay_leaf_dns_names" {
  description = "DNS SANs on the Relay leaf CSR (empty list when external relay is disabled)."
  value       = local.relay_tls_enabled ? tls_cert_request.relay_leaf[0].dns_names : []
}

output "leaf_expiry_times" {
  description = "RFC3339 validity_end_time of the Hub and Relay leaf certificates (for external expiry monitoring)."
  value = {
    hub   = one(tls_locally_signed_cert.hub_leaf[*].validity_end_time)
    relay = one(tls_locally_signed_cert.relay_leaf[*].validity_end_time)
  }
}

output "secret_manager_secrets" {
  description = "Secret Manager secret IDs and full CSI resource names (projects/<project>/secrets/<id>/versions/<ver>) when mode = \"secret_manager\", or null otherwise."
  value = local.sm_hop_tls_enabled ? {
    ca_secret_id        = local.sm_ca_secret_id
    hub_tls_secret_id   = local.sm_hub_tls_secret_id
    relay_tls_secret_id = local.sm_relay_tls_enabled ? local.sm_relay_tls_secret_id : null
    peer_secret_id      = local.sm_peer_enabled ? local.sm_peer_secret_id : null

    ca_resource_name        = "projects/${local.sm_project_id}/secrets/${local.sm_ca_secret_id}/versions/${local.sm_ca_version}"
    hub_tls_resource_name   = "projects/${local.sm_project_id}/secrets/${local.sm_hub_tls_secret_id}/versions/${local.sm_hub_tls_version}"
    relay_tls_resource_name = local.sm_relay_tls_enabled ? "projects/${local.sm_project_id}/secrets/${local.sm_relay_tls_secret_id}/versions/${local.sm_relay_tls_version}" : null
    peer_resource_name      = local.sm_peer_enabled ? "projects/${local.sm_project_id}/secrets/${local.sm_peer_secret_id}/versions/${local.sm_peer_version}" : null
  } : null
}
