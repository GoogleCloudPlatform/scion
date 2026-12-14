mock_provider "google" {}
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

run "secret_manager_external_relay_creates_shells_and_least_privilege_iam" {
  command = plan

  variables {
    mode               = "secret_manager"
    enable_hop_tls     = true
    enable_peer_secret = true
    server_name        = "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc"
    secret_manager = {
      project_id     = "example-project"
      hub_sa_email   = "tfha-gke-h3-hub@example-project.iam.gserviceaccount.com"
      relay_sa_email = "tfha-gke-h3-relay@example-project.iam.gserviceaccount.com"
    }
  }

  # Zero key material or Kubernetes Secrets in Terraform state.
  assert {
    condition = (
      length(tls_private_key.ca) == 0 &&
      length(tls_self_signed_cert.ca) == 0 &&
      length(tls_private_key.hub_leaf) == 0 &&
      length(tls_cert_request.hub_leaf) == 0 &&
      length(tls_locally_signed_cert.hub_leaf) == 0 &&
      length(tls_private_key.relay_leaf) == 0 &&
      length(tls_cert_request.relay_leaf) == 0 &&
      length(tls_locally_signed_cert.relay_leaf) == 0 &&
      length(random_password.peer) == 0 &&
      length(kubernetes_secret_v1.hub_tls) == 0 &&
      length(kubernetes_secret_v1.relay_tls) == 0 &&
      length(kubernetes_secret_v1.peer) == 0
    )
    error_message = "secret_manager mode must create zero tls_*, random_password, or kubernetes_secret_v1 resources"
  }

  # Four Secret Manager shells with canonical <hub>-conduit-* names.
  assert {
    condition = (
      length(google_secret_manager_secret.ca) == 1 &&
      length(google_secret_manager_secret.hub_tls) == 1 &&
      length(google_secret_manager_secret.relay_tls) == 1 &&
      length(google_secret_manager_secret.peer) == 1 &&
      google_secret_manager_secret.ca[0].secret_id == "tfha-gke-h3-conduit-ca" &&
      google_secret_manager_secret.hub_tls[0].secret_id == "tfha-gke-h3-conduit-tls-hub" &&
      google_secret_manager_secret.relay_tls[0].secret_id == "tfha-gke-h3-conduit-tls-relay" &&
      google_secret_manager_secret.peer[0].secret_id == "tfha-gke-h3-conduit-peer"
    )
    error_message = "secret_manager mode must create the four <hub>-conduit-* secret shells"
  }

  # Hub GSA -> ca, tls-hub, peer only (never tls-relay).
  assert {
    condition = (
      length(google_secret_manager_secret_iam_member.hub_reads_ca) == 1 &&
      length(google_secret_manager_secret_iam_member.hub_reads_hub_tls) == 1 &&
      length(google_secret_manager_secret_iam_member.hub_reads_peer) == 1 &&
      google_secret_manager_secret_iam_member.hub_reads_ca[0].secret_id == "tfha-gke-h3-conduit-ca" &&
      google_secret_manager_secret_iam_member.hub_reads_ca[0].role == "roles/secretmanager.secretAccessor" &&
      google_secret_manager_secret_iam_member.hub_reads_ca[0].member == "serviceAccount:tfha-gke-h3-hub@example-project.iam.gserviceaccount.com" &&
      google_secret_manager_secret_iam_member.hub_reads_hub_tls[0].secret_id == "tfha-gke-h3-conduit-tls-hub" &&
      google_secret_manager_secret_iam_member.hub_reads_hub_tls[0].role == "roles/secretmanager.secretAccessor" &&
      google_secret_manager_secret_iam_member.hub_reads_hub_tls[0].member == "serviceAccount:tfha-gke-h3-hub@example-project.iam.gserviceaccount.com" &&
      google_secret_manager_secret_iam_member.hub_reads_peer[0].secret_id == "tfha-gke-h3-conduit-peer" &&
      google_secret_manager_secret_iam_member.hub_reads_peer[0].role == "roles/secretmanager.secretAccessor" &&
      google_secret_manager_secret_iam_member.hub_reads_peer[0].member == "serviceAccount:tfha-gke-h3-hub@example-project.iam.gserviceaccount.com"
    )
    error_message = "Hub GSA must receive roles/secretmanager.secretAccessor on ca, tls-hub, and peer only"
  }

  # Relay GSA -> ca, tls-relay, peer only (never tls-hub).
  assert {
    condition = (
      length(google_secret_manager_secret_iam_member.relay_reads_ca) == 1 &&
      length(google_secret_manager_secret_iam_member.relay_reads_relay_tls) == 1 &&
      length(google_secret_manager_secret_iam_member.relay_reads_peer) == 1 &&
      google_secret_manager_secret_iam_member.relay_reads_ca[0].secret_id == "tfha-gke-h3-conduit-ca" &&
      google_secret_manager_secret_iam_member.relay_reads_ca[0].role == "roles/secretmanager.secretAccessor" &&
      google_secret_manager_secret_iam_member.relay_reads_ca[0].member == "serviceAccount:tfha-gke-h3-relay@example-project.iam.gserviceaccount.com" &&
      google_secret_manager_secret_iam_member.relay_reads_relay_tls[0].secret_id == "tfha-gke-h3-conduit-tls-relay" &&
      google_secret_manager_secret_iam_member.relay_reads_relay_tls[0].role == "roles/secretmanager.secretAccessor" &&
      google_secret_manager_secret_iam_member.relay_reads_relay_tls[0].member == "serviceAccount:tfha-gke-h3-relay@example-project.iam.gserviceaccount.com" &&
      google_secret_manager_secret_iam_member.relay_reads_peer[0].secret_id == "tfha-gke-h3-conduit-peer" &&
      google_secret_manager_secret_iam_member.relay_reads_peer[0].role == "roles/secretmanager.secretAccessor" &&
      google_secret_manager_secret_iam_member.relay_reads_peer[0].member == "serviceAccount:tfha-gke-h3-relay@example-project.iam.gserviceaccount.com"
    )
    error_message = "Relay GSA must receive roles/secretmanager.secretAccessor on ca, tls-relay, and peer only"
  }

  assert {
    condition = (
      output.hub_tls_secret_name == null &&
      output.relay_tls_secret_name == null &&
      output.ca_secret_name == null &&
      output.peer_secret_name == "tfha-gke-h3-conduit-peer" &&
      output.peer_secret_key == "SCION_SERVER_HUB_CONDUIT_PEERSECRET" &&
      output.peer_secret_checksum == sha256("v0") &&
      output.secret_manager_secrets.ca_resource_name == "projects/example-project/secrets/tfha-gke-h3-conduit-ca/versions/latest" &&
      output.secret_manager_secrets.hub_tls_resource_name == "projects/example-project/secrets/tfha-gke-h3-conduit-tls-hub/versions/latest" &&
      output.secret_manager_secrets.relay_tls_resource_name == "projects/example-project/secrets/tfha-gke-h3-conduit-tls-relay/versions/latest" &&
      output.secret_manager_secrets.peer_resource_name == "projects/example-project/secrets/tfha-gke-h3-conduit-peer/versions/latest"
    )
    error_message = "secret_manager outputs did not match expected CSI resource names and peer secret metadata"
  }
}

run "secret_manager_reference_existing_shells_and_rotation" {
  command = plan

  variables {
    mode                 = "secret_manager"
    enable_hop_tls       = true
    enable_peer_secret   = true
    server_name          = "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc"
    peer_secret_rotation = "2026-12-13-csi-rot1"
    secret_manager = {
      project_id          = "example-project"
      hub_sa_email        = "tfha-gke-h3-hub@example-project.iam.gserviceaccount.com"
      relay_sa_email      = "tfha-gke-h3-relay@example-project.iam.gserviceaccount.com"
      create_secrets      = false
      ca_secret_id        = "custom-ca"
      hub_tls_secret_id   = "custom-hub-tls"
      relay_tls_secret_id = "custom-relay-tls"
      peer_secret_id      = "custom-peer"
      ca_version          = "2"
      hub_tls_version     = "3"
      relay_tls_version   = "4"
      peer_version        = "5"
    }
  }

  assert {
    condition = (
      length(google_secret_manager_secret.ca) == 0 &&
      length(google_secret_manager_secret.hub_tls) == 0 &&
      length(google_secret_manager_secret.relay_tls) == 0 &&
      length(google_secret_manager_secret.peer) == 0
    )
    error_message = "create_secrets = false must not create Secret Manager secret shells"
  }

  assert {
    condition = (
      google_secret_manager_secret_iam_member.hub_reads_ca[0].secret_id == "custom-ca" &&
      google_secret_manager_secret_iam_member.hub_reads_hub_tls[0].secret_id == "custom-hub-tls" &&
      google_secret_manager_secret_iam_member.hub_reads_peer[0].secret_id == "custom-peer" &&
      google_secret_manager_secret_iam_member.relay_reads_ca[0].secret_id == "custom-ca" &&
      google_secret_manager_secret_iam_member.relay_reads_relay_tls[0].secret_id == "custom-relay-tls" &&
      google_secret_manager_secret_iam_member.relay_reads_peer[0].secret_id == "custom-peer"
    )
    error_message = "IAM bindings must target the referenced custom secret IDs"
  }

  assert {
    condition = (
      output.peer_secret_checksum == sha256("2026-12-13-csi-rot1") &&
      output.secret_manager_secrets.ca_resource_name == "projects/example-project/secrets/custom-ca/versions/2" &&
      output.secret_manager_secrets.hub_tls_resource_name == "projects/example-project/secrets/custom-hub-tls/versions/3" &&
      output.secret_manager_secrets.relay_tls_resource_name == "projects/example-project/secrets/custom-relay-tls/versions/4" &&
      output.secret_manager_secrets.peer_resource_name == "projects/example-project/secrets/custom-peer/versions/5"
    )
    error_message = "rotation checksum and pinned CSI resource names must reflect inputs"
  }
}

run "secret_manager_multi_replica_in_process_hub_only" {
  command = plan

  variables {
    mode               = "secret_manager"
    enable_hop_tls     = true
    enable_peer_secret = false
    server_name        = "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc"
    secret_manager = {
      project_id   = "example-project"
      hub_sa_email = "tfha-gke-h3-hub@example-project.iam.gserviceaccount.com"
    }
  }

  assert {
    condition = (
      length(google_secret_manager_secret.ca) == 1 &&
      length(google_secret_manager_secret.hub_tls) == 1 &&
      length(google_secret_manager_secret.relay_tls) == 0 &&
      length(google_secret_manager_secret.peer) == 0 &&
      length(google_secret_manager_secret_iam_member.hub_reads_ca) == 1 &&
      length(google_secret_manager_secret_iam_member.hub_reads_hub_tls) == 1 &&
      length(google_secret_manager_secret_iam_member.hub_reads_peer) == 0 &&
      length(google_secret_manager_secret_iam_member.relay_reads_ca) == 0 &&
      length(google_secret_manager_secret_iam_member.relay_reads_relay_tls) == 0 &&
      length(google_secret_manager_secret_iam_member.relay_reads_peer) == 0 &&
      output.peer_secret_name == null &&
      output.peer_secret_checksum == null &&
      output.secret_manager_secrets.relay_tls_resource_name == null &&
      output.secret_manager_secrets.peer_resource_name == null
    )
    error_message = "in_process multi-replica secret_manager mode must only create ca and hub_tls shells and Hub IAM bindings"
  }
}

run "reject_secret_manager_missing_config" {
  command = plan

  variables {
    mode               = "secret_manager"
    enable_hop_tls     = true
    enable_peer_secret = false
    server_name        = "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc"
  }

  expect_failures = [
    var.secret_manager,
  ]
}

run "reject_secret_manager_missing_relay_sa" {
  command = plan

  variables {
    mode               = "secret_manager"
    enable_hop_tls     = true
    enable_peer_secret = true
    server_name        = "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc"
    secret_manager = {
      project_id   = "example-project"
      hub_sa_email = "tfha-gke-h3-hub@example-project.iam.gserviceaccount.com"
    }
  }

  expect_failures = [
    var.secret_manager,
  ]
}

run "reject_secret_manager_config_in_terraform_mode" {
  command = plan

  variables {
    mode               = "terraform"
    enable_hop_tls     = false
    enable_peer_secret = false
    secret_manager = {
      project_id   = "example-project"
      hub_sa_email = "tfha-gke-h3-hub@example-project.iam.gserviceaccount.com"
    }
  }

  expect_failures = [
    var.secret_manager,
  ]
}

run "reject_existing_secrets_in_secret_manager_mode" {
  command = plan

  variables {
    mode               = "secret_manager"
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
