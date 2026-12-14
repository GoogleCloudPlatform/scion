mock_provider "kubernetes" {}
mock_provider "random" {}
mock_provider "tls" {}

variables {
  hub_name  = "tfha-gke-h3"
  namespace = "tfha-gke-h3-system"
}

run "disabled_creates_zero_resources" {
  command = plan

  variables {
    enable_hop_tls     = false
    enable_peer_secret = false
  }

  assert {
    condition     = length(tls_private_key.ca) == 0
    error_message = "CA key must not be created when enable_hop_tls is false"
  }

  assert {
    condition     = length(kubernetes_secret_v1.hub_tls) == 0 && length(kubernetes_secret_v1.relay_tls) == 0 && length(kubernetes_secret_v1.peer) == 0
    error_message = "no Conduit Secrets may be created when disabled"
  }

  assert {
    condition     = output.hub_tls_secret_name == null && output.relay_tls_secret_name == null && output.peer_secret_name == null && output.peer_secret_checksum == null
    error_message = "all outputs must be null when disabled"
  }
}

run "multi_replica_in_process_creates_hub_leaf_only" {
  command = plan

  variables {
    enable_hop_tls     = true
    enable_peer_secret = false
    server_name        = "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc"
  }

  assert {
    condition     = length(tls_private_key.ca) == 1 && length(kubernetes_secret_v1.hub_tls) == 1
    error_message = "multi-replica in_process must create CA and Hub leaf Secret"
  }

  assert {
    condition     = length(tls_private_key.relay_leaf) == 0 && length(kubernetes_secret_v1.relay_tls) == 0 && length(kubernetes_secret_v1.peer) == 0
    error_message = "multi-replica in_process must not create Relay leaf or peer Secret"
  }

  assert {
    condition     = output.hub_tls_secret_name == "tfha-gke-h3-conduit-tls-hub"
    error_message = "Hub leaf secret name must be <hub>-conduit-tls-hub"
  }

  assert {
    condition     = contains(output.hub_leaf_dns_names, "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc")
    error_message = "Hub leaf SAN must include server_name"
  }
}

run "external_relay_creates_two_distinct_leaves_and_peer_secret" {
  command = plan

  variables {
    enable_hop_tls     = true
    enable_peer_secret = true
    server_name        = "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc"
  }

  assert {
    condition     = length(kubernetes_secret_v1.hub_tls) == 1 && length(kubernetes_secret_v1.relay_tls) == 1 && length(kubernetes_secret_v1.peer) == 1
    error_message = "external relay must create Hub leaf, Relay leaf, and peer Secrets"
  }

  assert {
    condition     = output.hub_tls_secret_name == "tfha-gke-h3-conduit-tls-hub" && output.relay_tls_secret_name == "tfha-gke-h3-conduit-tls-relay"
    error_message = "Hub and Relay leaf Secrets must have distinct -hub and -relay names"
  }

  assert {
    condition     = output.peer_secret_name == "tfha-gke-h3-conduit-peer" && output.peer_secret_key == "SCION_SERVER_HUB_CONDUIT_PEERSECRET"
    error_message = "peer secret name/key mismatch"
  }

  assert {
    condition     = output.peer_secret_checksum == sha256("v0")
    error_message = "default peer_secret_checksum must be sha256(\"v0\")"
  }

  assert {
    condition     = output.hub_leaf_dns_names == output.relay_leaf_dns_names && contains(output.relay_leaf_dns_names, "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc")
    error_message = "Hub and Relay leaf SANs must match server_name"
  }
}

run "peer_secret_rotation_updates_keeper_and_checksum" {
  command = plan

  variables {
    enable_hop_tls       = true
    enable_peer_secret   = true
    server_name          = "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc"
    peer_secret_rotation = "2026-12-13"
  }

  assert {
    condition     = random_password.peer[0].keepers["rotation"] == "2026-12-13"
    error_message = "random_password.peer keeper must track peer_secret_rotation"
  }

  assert {
    condition     = output.peer_secret_checksum == sha256("2026-12-13")
    error_message = "peer_secret_checksum must update when peer_secret_rotation changes"
  }
}

run "reject_peer_secret_without_hop_tls" {
  command = plan

  variables {
    enable_hop_tls     = false
    enable_peer_secret = true
  }

  expect_failures = [
    var.enable_peer_secret,
  ]
}

run "reject_hop_tls_without_server_name" {
  command = plan

  variables {
    enable_hop_tls = true
    server_name    = ""
  }

  expect_failures = [
    var.server_name,
  ]
}
