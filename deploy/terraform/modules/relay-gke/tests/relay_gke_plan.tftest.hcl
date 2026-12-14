mock_provider "helm" {}

variables {
  project_id           = "example-project"
  hub_name             = "tfha-gke-h3"
  namespace            = "tfha-gke-h3-system"
  image_repository     = "us-central1-docker.pkg.dev/example-project/example-repo/scion-hub-gke"
  image_digest         = "sha256:feedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedface"
  hub_image_digest     = "sha256:feedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedface"
  replicas             = 3
  enable_pdb           = true
  hub_internal_url     = "https://tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc:9443"
  public_url           = "https://tfha-gke-h3.example.com"
  server_name          = "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc"
  tls_secret_name      = "tfha-gke-h3-conduit-tls-relay"
  peer_secret_name     = "tfha-gke-h3-conduit-peer"
  peer_secret_checksum = "0270da4daac514f30bece5788a87ad7b800f59476d0d7e6f70d4b61fbc4f5e9e"
  relay_sa_email       = "tfha-gke-h3-relay@example-project.iam.gserviceaccount.com"
  sql_connection_name  = "example-project:us-central1:tfha-pg"
  db_name              = "tfha_gke_h3"
  db_user              = "tfha-gke-h3-relay@example-project.iam"
  hub_replica_count    = 2
  boot_prerequisites = {
    hub_release_revision    = "1"
    relay_workload_identity = "serviceAccount:example-project.svc.id.goog[tfha-gke-h3-system/scion-relay]"
    relay_iam_grants        = "grant-1,grant-2"
    relay_db_user           = "tfha-gke-h3-relay@example-project.iam"
  }
}

run "chart_ci_iam_fixture_matches_chart_values" {
  command = plan

  assert {
    condition     = var.db_auth == "iam"
    error_message = "db_auth must default to \"iam\"."
  }

  assert {
    condition = (
      yamlencode(output.chart_values) == yamlencode(
        yamldecode(file("${path.module}/../../../helm/scion-relay/ci/values-iam.yaml"))
      )
    )
    error_message = "modules/relay-gke default IAM chart_values drifted from deploy/helm/scion-relay/ci/values-iam.yaml"
  }

  assert {
    condition     = length(helm_release.relay.set_sensitive) == 0
    error_message = "IAM auth must not pass set_sensitive database.password"
  }

  assert {
    condition     = helm_release.relay.name == "tfha-gke-h3-scion-relay"
    error_message = "helm_release.relay must be named <hub>-scion-relay"
  }

  assert {
    condition     = contains(output.boot_prerequisites_keys, "hub_release_revision")
    error_message = "boot_prerequisites must carry hub_release_revision"
  }
}

run "chart_ci_password_fixture_matches_chart_values" {
  command = plan

  variables {
    db_auth              = "password"
    db_user              = "tfha-gke-h3-relay"
    db_password          = "placeholder-not-a-real-relay-password"
    db_password_rotation = "2026-10-06"
  }

  assert {
    condition = (
      yamlencode(output.chart_values) == yamlencode(merge(
        yamldecode(file("${path.module}/../../../helm/scion-relay/ci/values-terraform-relay-gke.yaml")),
        {
          database = {
            for k, v in yamldecode(file("${path.module}/../../../helm/scion-relay/ci/values-terraform-relay-gke.yaml")).database :
            k => v if k != "password"
          }
        }
      ))
    )
    error_message = "modules/relay-gke password chart_values drifted from deploy/helm/scion-relay/ci/values-terraform-relay-gke.yaml (minus database.password)"
  }

  assert {
    condition     = length(helm_release.relay.set_sensitive) == 1
    error_message = "password auth must pass set_sensitive database.password"
  }
}

run "iam_auth_ignores_db_password_rotation_annotation" {
  command = plan

  variables {
    db_auth              = "iam"
    db_password_rotation = "2026-10-06"
  }

  assert {
    condition     = !contains(keys(output.chart_values), "podAnnotations")
    error_message = "IAM auth must not set scion.dev/db-password-rotation podAnnotation."
  }
}

run "check_relay_image_matches_hub_warns_on_skew" {
  command = plan

  variables {
    image_digest       = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    allow_version_skew = false
  }

  expect_failures = [
    check.relay_image_matches_hub,
  ]
}

run "check_relay_image_matches_hub_passes_with_allow_version_skew" {
  command = plan

  variables {
    image_digest       = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    allow_version_skew = true
  }

  assert {
    condition     = output.chart_values.image.digest == "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    error_message = "allow_version_skew = true must allow differing digests without check failure"
  }
}

run "check_relay_replicas_ha_warns_on_single_replica" {
  command = plan

  variables {
    replicas   = 1
    enable_pdb = false
  }

  expect_failures = [
    check.relay_replicas_ha,
  ]
}

run "enable_pdb_false_passes_explicit_false_for_multi_replica" {
  command = plan

  variables {
    replicas   = 2
    enable_pdb = false
  }

  assert {
    condition     = output.chart_values.pdb.enabled == false
    error_message = "enable_pdb = false with replicas > 1 must explicitly pass pdb.enabled = false to override chart default \"auto\"."
  }
}

run "check_lifetime_cap_below_lb_timeout_warns_when_exceeded" {
  command = plan

  variables {
    lifetime_cap_seconds   = 86400
    lb_backend_timeout_sec = 86400
  }

  expect_failures = [
    check.lifetime_cap_below_lb_timeout,
  ]
}

run "check_lifetime_cap_zero_uses_3500s_binary_default" {
  command = plan

  variables {
    lifetime_cap_seconds   = 0
    lb_backend_timeout_sec = 600
  }

  expect_failures = [
    check.lifetime_cap_below_lb_timeout,
  ]
}

run "check_connection_budget_warns_including_listen_overhead" {
  command = plan

  variables {
    hub_replica_count     = 2
    hub_db_max_open_conns = 10
    replicas              = 3
    db_max_open_conns     = 10
    # 2*10 + 3*(10+1) = 53 > 52 (without +1 LISTEN it would be 50 <= 52!)
    max_connections_budget = 52
  }

  expect_failures = [
    check.connection_budget,
  ]
}

run "reject_insufficient_shutdown_margin" {
  command = plan

  variables {
    shutdown_grace_seconds           = 35
    termination_grace_period_seconds = 45
  }

  expect_failures = [
    var.termination_grace_period_seconds,
  ]
}

run "reject_insufficient_shutdown_margin_with_prestop" {
  command = plan

  variables {
    shutdown_grace_seconds           = 26
    termination_grace_period_seconds = 45
  }

  expect_failures = [
    var.termination_grace_period_seconds,
  ]
}

run "pre_stop_sleep_seconds_zero_allows_tighter_grace_and_reaches_chart" {
  command = plan

  variables {
    pre_stop_sleep_seconds           = 0
    shutdown_grace_seconds           = 30
    termination_grace_period_seconds = 45
  }

  assert {
    condition     = output.chart_values.preStopSleepSeconds == 0
    error_message = "preStopSleepSeconds must be passed through to chart_values when set to 0."
  }
}

run "reject_custom_pre_stop_exceeding_margin" {
  command = plan

  variables {
    pre_stop_sleep_seconds           = 10
    shutdown_grace_seconds           = 25
    termination_grace_period_seconds = 45
  }

  expect_failures = [
    var.termination_grace_period_seconds,
  ]
}

run "reject_negative_pre_stop_sleep_seconds" {
  command = plan

  variables {
    pre_stop_sleep_seconds = -1
  }

  expect_failures = [
    var.pre_stop_sleep_seconds,
  ]
}

run "reject_fractional_pre_stop_sleep_seconds" {
  command = plan

  variables {
    pre_stop_sleep_seconds = 2.5
  }

  expect_failures = [
    var.pre_stop_sleep_seconds,
  ]
}
