output "hub_tls_secret_name" {
  description = "Name of the Kubernetes Secret holding the Hub leaf TLS cert, key, and CA bundle (<hub>-conduit-tls-hub), or null when hop TLS is disabled."
  value       = local.hub_tls_enabled ? kubernetes_secret_v1.hub_tls[0].metadata[0].name : null
}

output "relay_tls_secret_name" {
  description = "Name of the Kubernetes Secret holding the Relay leaf TLS cert, key, and CA bundle (<hub>-conduit-tls-relay), or null when external relay is disabled."
  value       = local.relay_tls_enabled ? kubernetes_secret_v1.relay_tls[0].metadata[0].name : null
}

output "peer_secret_name" {
  description = "Name of the Kubernetes Secret holding the shared HMAC relay-peer secret (<hub>-conduit-peer), or null when external relay is disabled."
  value       = local.peer_secret_enabled ? kubernetes_secret_v1.peer[0].metadata[0].name : null
}

output "peer_secret_key" {
  description = "Key inside peer_secret_name holding the HMAC peer secret."
  value       = local.peer_secret_key
}

output "peer_secret_checksum" {
  description = "Plan-time-known SHA-256 hash of peer_secret_rotation (or \"v0\" when unset), never derived from secret bytes. Placed on Hub and Relay pod annotations to roll pods on rotation."
  value       = local.peer_secret_enabled ? local.peer_secret_checksum : null
}

output "server_name" {
  description = "DNS SAN encoded into the Hub and Relay leaf certificates, or null when hop TLS is disabled."
  value       = local.hub_tls_enabled ? var.server_name : null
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
