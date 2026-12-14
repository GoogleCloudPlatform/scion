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

run "existing_secret_external_relay_creates_zero_resources" {
  command = plan

  variables {
    mode               = "existing_secret"
    enable_hop_tls     = true
    enable_peer_secret = true
    server_name        = "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc"
    existing_secrets = {
      hub_tls_secret   = "ext-hub-tls"
      relay_tls_secret = "ext-relay-tls"
      ca_secret        = "ext-ca-bundle"
      peer_secret      = "ext-peer-hmac"
    }
  }

  assert {
    condition = (
      length(tls_private_key.ca) == 0 &&
      length(tls_self_signed_cert.ca) == 0 &&
      length(tls_private_key.hub_leaf) == 0 &&
      length(tls_cert_request.hub_leaf) == 0 &&
      length(tls_locally_signed_cert.hub_leaf) == 0 &&
      length(tls_private_key.relay_leaf) == 0 &&
      length(tls_cert_request.relay_leaf) == 0 &&
      length(tls_locally_signed_cert.relay_leaf) == 0
    )
    error_message = "existing_secret mode must create zero tls_* resources"
  }

  assert {
    condition     = length(random_password.peer) == 0
    error_message = "existing_secret mode must create zero random_password resources"
  }

  assert {
    condition = (
      length(kubernetes_secret_v1.hub_tls) == 0 &&
      length(kubernetes_secret_v1.relay_tls) == 0 &&
      length(kubernetes_secret_v1.peer) == 0
    )
    error_message = "existing_secret mode must create zero kubernetes_secret_v1 resources"
  }

  assert {
    condition = (
      output.hub_tls_secret_name == "ext-hub-tls" &&
      output.relay_tls_secret_name == "ext-relay-tls" &&
      output.ca_secret_name == "ext-ca-bundle" &&
      output.peer_secret_name == "ext-peer-hmac" &&
      output.peer_secret_key == "SCION_SERVER_HUB_CONDUIT_PEERSECRET"
    )
    error_message = "existing_secret outputs must pass through operator-supplied Secret names and default peer_secret_key"
  }

  assert {
    condition = (
      output.peer_secret_checksum == sha256("v0") &&
      output.server_name == "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc" &&
      length(output.hub_leaf_dns_names) == 0 &&
      length(output.relay_leaf_dns_names) == 0 &&
      output.leaf_expiry_times.hub == null &&
      output.leaf_expiry_times.relay == null
    )
    error_message = "existing_secret metadata outputs did not match expected values"
  }
}

run "existing_secret_custom_key_and_rotation_without_ca_secret" {
  command = plan

  variables {
    mode                 = "existing_secret"
    enable_hop_tls       = true
    enable_peer_secret   = true
    server_name          = "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc"
    peer_secret_rotation = "2026-12-13-rot1"
    existing_secrets = {
      hub_tls_secret   = "ext-hub-tls"
      relay_tls_secret = "ext-relay-tls"
      peer_secret      = "ext-peer-hmac"
      peer_secret_key  = "CUSTOM_PEER_KEY"
    }
  }

  assert {
    condition = (
      length(tls_private_key.ca) == 0 &&
      length(random_password.peer) == 0 &&
      length(kubernetes_secret_v1.hub_tls) == 0 &&
      length(kubernetes_secret_v1.relay_tls) == 0 &&
      length(kubernetes_secret_v1.peer) == 0
    )
    error_message = "existing_secret mode must create zero key/secret resources"
  }

  assert {
    condition = (
      output.ca_secret_name == null &&
      output.peer_secret_key == "CUSTOM_PEER_KEY" &&
      output.peer_secret_checksum == sha256("2026-12-13-rot1")
    )
    error_message = "existing_secret mode must support omitted ca_secret, custom peer_secret_key, and peer_secret_rotation checksum"
  }
}

run "existing_secret_multi_replica_in_process_hub_tls_only" {
  command = plan

  variables {
    mode               = "existing_secret"
    enable_hop_tls     = true
    enable_peer_secret = false
    server_name        = "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc"
    existing_secrets = {
      hub_tls_secret = "ext-hub-tls"
    }
  }

  assert {
    condition = (
      length(tls_private_key.ca) == 0 &&
      length(kubernetes_secret_v1.hub_tls) == 0 &&
      output.hub_tls_secret_name == "ext-hub-tls" &&
      output.relay_tls_secret_name == null &&
      output.peer_secret_name == null &&
      output.peer_secret_checksum == null
    )
    error_message = "existing_secret mode with enable_peer_secret = false must only require hub_tls_secret and create zero resources"
  }
}

run "reject_existing_secret_missing_hub_tls" {
  command = plan

  variables {
    mode               = "existing_secret"
    enable_hop_tls     = true
    enable_peer_secret = false
    server_name        = "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc"
  }

  expect_failures = [
    var.existing_secrets,
  ]
}

run "reject_existing_secret_missing_relay_or_peer" {
  command = plan

  variables {
    mode               = "existing_secret"
    enable_hop_tls     = true
    enable_peer_secret = true
    server_name        = "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc"
    existing_secrets = {
      hub_tls_secret = "ext-hub-tls"
    }
  }

  expect_failures = [
    var.existing_secrets,
  ]
}

run "reject_existing_secrets_in_terraform_mode" {
  command = plan

  variables {
    mode               = "terraform"
    enable_hop_tls     = false
    enable_peer_secret = false
    existing_secrets = {
      hub_tls_secret = "ext-hub-tls"
    }
  }

  expect_failures = [
    var.existing_secrets,
  ]
}

run "reject_invalid_mode" {
  command = plan

  variables {
    mode = "unknown_mode"
  }

  expect_failures = [
    var.mode,
  ]
}
