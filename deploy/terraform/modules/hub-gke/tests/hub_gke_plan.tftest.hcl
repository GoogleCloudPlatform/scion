# Plan-mode coverage for modules/hub-gke under mock providers: no cluster,
# no credentials. Proves which resources exist in each first-install state
# and that the values handed to the chart are the ones the design pins. It
# cannot prove the chart renders with them (the chart's own helm-template
# checks do that) or that the hub boots; those are the operator's live checks.
mock_provider "google" {}
mock_provider "kubernetes" {}
mock_provider "helm" {}
mock_provider "random" {}
mock_provider "tls" {}

variables {
  project_id          = "tfha-test-project"
  region              = "us-central1"
  hub_name            = "tfha-gke-h3"
  public_url          = "https://tfha-gke-h3.example.com"
  iap_audience        = "/projects/123456789012/global/backendServices/4242424242"
  image_repository    = "us-central1-docker.pkg.dev/tfha-test-project/tfha-scion/scion-hub-gke"
  image_digest        = "sha256:feedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedface"
  hub_sa_email        = "tfha-gke-h3-hub@tfha-test-project.iam.gserviceaccount.com"
  transport_sa_email  = "tfha-gke-h3-transport@tfha-test-project.iam.gserviceaccount.com"
  image_registry      = "us-central1-docker.pkg.dev/tfha-test-project/tfha-scion"
  runtime_namespace   = "tfha-gke-h3"
  db_name             = "tfha_gke_h3"
  db_user             = "tfha-gke-h3"
  db_password         = "not-a-real-password"
  sql_connection_name = "tfha-test-project:us-central1:tfha-pg"
  iap_oauth_client_id = "123456789-abc.apps.googleusercontent.com"
  neg_zones           = ["us-central1-a", "us-central1-b", "us-central1-c"]

  nfs = {
    server  = "192.0.2.10"
    export  = "/scion/tfha-gke-h3"
    pv_name = "tfha-gke-h3-nfs"
  }
}

run "client_id_set_installs_the_hub" {
  command = plan

  assert {
    condition     = length(helm_release.hub) == 1 && output.hub_installed
    error_message = "with iap_oauth_client_id set, the Helm release must be planned and hub_installed true."
  }

  assert {
    condition     = helm_release.hub[0].namespace == "tfha-gke-h3-system" && helm_release.hub[0].name == "tfha-gke-h3"
    error_message = "release must be named after the hub, in <hub>-system."
  }

  assert {
    condition     = helm_release.hub[0].values == tolist([yamlencode(output.chart_values)])
    error_message = "the release's values must be exactly the chart_values output."
  }

  assert {
    condition     = output.chart_values.image.digest == "sha256:feedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedface" && !contains(keys(output.chart_values.image), "tag")
    error_message = "the hub image must be pinned by digest, with no tag."
  }

  assert {
    condition     = output.chart_values.image.repository == "us-central1-docker.pkg.dev/tfha-test-project/tfha-scion/scion-hub-gke"
    error_message = "image repository must be <AR repo>/scion-hub-gke."
  }

  assert {
    condition     = output.chart_values.database.driver == "postgres" && output.chart_values.database.auth == "password"
    error_message = "database must be postgres with auth=password."
  }

  assert {
    condition     = !contains(keys(output.chart_values.database), "password")
    error_message = "the DB password must not be in the plain values; it goes through set_sensitive."
  }

  assert {
    condition     = output.chart_values.auth.proxy.iap.audience == "/projects/123456789012/global/backendServices/4242424242"
    error_message = "auth.proxy.iap.audience must be the front's iap_audience."
  }

  assert {
    condition     = output.chart_values.hub.baseUrl == "https://tfha-gke-h3.example.com" && output.chart_values.hub.hubId == "tfha-gke-h3"
    error_message = "hub.baseUrl must be the front's public_url and hub.hubId the hub name."
  }

  assert {
    condition = (
      output.chart_values.auth.transport.mode == "iap" &&
      output.chart_values.auth.transport.oidcAudience == "123456789-abc.apps.googleusercontent.com" &&
      output.chart_values.auth.transport.platformAuthSa == "tfha-gke-h3-transport@tfha-test-project.iam.gserviceaccount.com"
    )
    error_message = "transport must be iap with the client ID as oidcAudience and the transport SA as platformAuthSa."
  }

  assert {
    condition     = output.chart_values.auth.existingSecret == kubernetes_secret_v1.session[0].metadata[0].name
    error_message = "the chart must read the Terraform-managed session secret."
  }

  assert {
    condition = (
      output.chart_values.secrets.backend == "gcpsm" &&
      output.chart_values.storage.provider == "gcs" &&
      output.chart_values.cloudsql.enabled &&
      output.chart_values.cloudsql.privateIp == true &&
      output.chart_values.serviceAccount.name == "scion-hub" &&
      output.chart_values.serviceAccount.gcpServiceAccount == "tfha-gke-h3-hub@tfha-test-project.iam.gserviceaccount.com" &&
      output.chart_values.rbac.create &&
      output.chart_values.runtime.namespace == "tfha-gke-h3"
    )
    error_message = "gcpsm/gcs/cloudsql/serviceAccount/rbac/runtime values are not as designed."
  }

  assert {
    condition = (
      output.chart_values.workspaceStorage.nfs.enabled == true &&
      output.chart_values.workspaceStorage.nfs.server == "192.0.2.10" &&
      output.chart_values.workspaceStorage.nfs.export == "/scion/tfha-gke-h3" &&
      output.chart_values.workspaceStorage.nfs.mountRoot == "/mnt/scion-nfs" &&
      output.chart_values.workspaceStorage.nfs.shareId == "tfha-gke-h3" &&
      output.chart_values.workspaceStorage.nfs.pvName == "tfha-gke-h3-nfs" &&
      output.chart_values.workspaceStorage.nfs.subpathRoot == "projects"
    )
    error_message = "workspaceStorage.nfs must be enabled with the hub's server, export, mountRoot, shareId (= hub_name), pvName and subpathRoot."
  }

  assert {
    condition = (
      length(keys(output.chart_values.workspaceStorage.nfs)) == 7 &&
      jsonencode(keys(output.chart_values.hub.securityContext)) == jsonencode(["runAsGroup", "runAsUser"])
    )
    error_message = "workspaceStorage.nfs must carry exactly the seven chart keys, and hub.securityContext only runAsUser and runAsGroup."
  }

  assert {
    condition = (
      output.chart_values.hub.securityContext.runAsUser == 1000 &&
      output.chart_values.hub.securityContext.runAsGroup == 1000
    )
    error_message = "hub.securityContext.runAsUser/runAsGroup must default to 1000."
  }

  assert {
    condition     = try(output.chart_values.config.extra.server.workspace_storage, null) == null
    error_message = "config.extra must not carry server.workspace_storage; the chart refuses it alongside workspaceStorage.nfs."
  }

  assert {
    condition     = try(output.chart_values.config.extra.server.project_storage, null) == null
    error_message = "config.extra must not carry server.project_storage; the chart renders it from workspaceStorage.nfs."
  }

  assert {
    condition     = !contains(keys(output.chart_values.hub), "podAnnotations")
    error_message = "no rotation marker means no rotation annotation."
  }

  # Default: both values are left out, so the chart's own defaults ("" and
  # false) apply and existing hubs' values do not change.
  assert {
    condition     = !contains(keys(output.chart_values.hub), "testIdentities") && !contains(keys(output.chart_values.hub), "hubClass")
    error_message = "test_identities_enabled defaults to false and must leave hub.testIdentities and hub.hubClass out of the chart values."
  }

  assert {
    condition     = output.chart_values.runtime.gke == false
    error_message = "agent_runtime_gke_mode defaults to false, so chart_values.runtime.gke must be false (matching hub-identity and chart RBAC)."
  }

  assert {
    condition     = output.chart_values.runtime.gcpServiceAccount == ""
    error_message = "agent_sa_email defaults to empty string, so chart_values.runtime.gcpServiceAccount must default to \"\"."
  }

  assert {
    condition = jsondecode(kubernetes_service_v1.neg.metadata[0].annotations["cloud.google.com/neg"]) == {
      exposed_ports = { "8080" = { name = "tfha-gke-h3-hub-neg" } }
      zones         = ["us-central1-a", "us-central1-b", "us-central1-c"]
    }
    error_message = "the NEG Service must expose port 8080 as a standalone NEG named <hub>-hub-neg, pre-provisioned in every neg_zones zone."
  }

  assert {
    condition = kubernetes_service_v1.neg.spec[0].selector == tomap({
      "app.kubernetes.io/name"     = "scion-hub"
      "app.kubernetes.io/instance" = "tfha-gke-h3"
    })
    error_message = "the NEG Service must select the chart's pods by its selector labels."
  }

  assert {
    condition     = google_storage_bucket.artifacts.name == "tfha-test-project-tfha-gke-h3-artifacts" && google_storage_bucket.artifacts.uniform_bucket_level_access
    error_message = "artifacts bucket must be <project>-<hub>-artifacts with UBLA."
  }

  assert {
    condition = anytrue([
      for r in google_storage_bucket.artifacts.lifecycle_rule :
      one(r.condition).with_state == "ARCHIVED" && one(r.condition).age == 30 && one(r.action).type == "Delete"
    ])
    error_message = "artifacts bucket must keep the ARCHIVED Delete (age 30) lifecycle rule."
  }

  assert {
    condition = anytrue([
      for r in google_storage_bucket.artifacts.lifecycle_rule :
      one(r.condition).with_state == "ANY" && one(r.condition).age == 7 && one(r.action).type == "AbortIncompleteMultipartUpload"
    ])
    error_message = "artifacts bucket must keep the AbortIncompleteMultipartUpload (age 7) lifecycle rule."
  }

  assert {
    condition = anytrue([
      for r in google_storage_bucket.artifacts.lifecycle_rule :
      one(r.action).type == "Delete" &&
      one(r.condition).age == 8 &&
      one(r.condition).with_state == "ANY" &&
      one(r.condition).matches_prefix == tolist(["uploads-staging/"])
    ])
    error_message = "artifacts bucket must include a Delete lifecycle rule with age = 8 and matches_prefix = [\"uploads-staging/\"] (ptone/scion#8654 §3.13, p4-staging-lifecycle-age)."
  }
}

run "hub_run_as_ids_reach_the_security_context" {
  command = plan

  variables {
    hub_run_as_uid = 2001
    hub_run_as_gid = 2002
  }

  assert {
    condition = (
      output.chart_values.hub.securityContext.runAsUser == 2001 &&
      output.chart_values.hub.securityContext.runAsGroup == 2002
    )
    error_message = "hub_run_as_uid/gid must map to hub.securityContext.runAsUser/runAsGroup."
  }
}

run "client_id_null_skips_the_release" {
  command = plan

  variables {
    iap_oauth_client_id = null
  }

  assert {
    condition     = length(helm_release.hub) == 0 && !output.hub_installed
    error_message = "with no client ID, no Helm release may be planned and hub_installed must be false."
  }

  assert {
    condition     = length(kubernetes_secret_v1.session) == 0 && length(random_password.session) == 0
    error_message = "the session secret is only needed by the release and is gated with it."
  }

  # The release's surroundings are still created, so the front door can be
  # built and the NEG race measured on the first apply.
  assert {
    condition     = kubernetes_service_v1.neg.metadata[0].namespace == "tfha-gke-h3-system"
    error_message = "the NEG Service must still be planned without a client ID."
  }
}

run "rotation_marker_rolls_pods" {
  command = plan

  variables {
    db_password_rotation = "2026-10-06"
    nfs = {
      server  = "nfs.example.com"
      export  = "/example-export/tfha-gke-h3"
      pv_name = "tfha-gke-h3-nfs"
    }
  }

  assert {
    condition     = output.chart_values.hub.podAnnotations["scion.dev/db-password-rotation"] == "2026-10-06"
    error_message = "a rotation marker must land in a pod annotation so the pods roll with the new password."
  }
}

run "agent_runtime_gke_mode_passes_through" {
  command = plan

  variables {
    agent_runtime_gke_mode = true
  }

  assert {
    condition     = output.chart_values.runtime.gke == true
    error_message = "agent_runtime_gke_mode = true must reach the chart as runtime.gke = true."
  }
}

run "test_identities_enabled_reaches_the_chart" {
  command = plan

  variables {
    test_identities_enabled = true
  }

  assert {
    condition     = output.chart_values.hub.hubClass == "test" && output.chart_values.hub.testIdentities.enabled == true
    error_message = "test_identities_enabled = true must set the chart's hub.hubClass to \"test\" and hub.testIdentities.enabled to true."
  }

  assert {
    condition     = helm_release.hub[0].values == tolist([yamlencode(output.chart_values)])
    error_message = "the release's values must still be exactly the chart_values output."
  }
}

run "test_identities_explicit_false_adds_nothing" {
  command = plan

  variables {
    test_identities_enabled = false
  }

  assert {
    condition     = !contains(keys(output.chart_values.hub), "testIdentities") && !contains(keys(output.chart_values.hub), "hubClass")
    error_message = "test_identities_enabled = false must leave hub.testIdentities and hub.hubClass out (the chart defaults are false and \"\")."
  }
}

run "tag_in_repository_rejected" {
  command = plan

  variables {
    image_repository = "us-central1-docker.pkg.dev/tfha-test-project/tfha-scion/scion-hub-gke:latest"
  }

  expect_failures = [var.image_repository]
}

run "non_digest_rejected" {
  command = plan

  variables {
    image_digest = "latest"
  }

  expect_failures = [var.image_digest]
}

run "wildcard_neg_zone_rejected" {
  command = plan

  variables {
    neg_zones = ["*"]
  }

  expect_failures = [var.neg_zones]
}

# The NFS validations mirror the chart's scion-hub.nfsWorkspace guards.
run "empty_nfs_server_rejected" {
  command = plan

  variables {
    nfs = {
      server  = "  "
      export  = "/scion/tfha-gke-h3"
      pv_name = "tfha-gke-h3-nfs"
    }
  }

  expect_failures = [var.nfs]
}

run "relative_nfs_export_rejected" {
  command = plan

  variables {
    nfs = {
      server  = "192.0.2.10"
      export  = "scion/tfha-gke-h3"
      pv_name = "tfha-gke-h3-nfs"
    }
  }

  expect_failures = [var.nfs]
}

run "empty_nfs_pv_name_accepted" {
  command = plan

  variables {
    nfs = {
      server  = "192.0.2.10"
      export  = "/scion/tfha-gke-h3"
      pv_name = ""
    }
  }

  assert {
    condition     = output.chart_values.workspaceStorage.nfs.pvName == ""
    error_message = "An empty nfs.pv_name must be accepted and render an empty workspaceStorage.nfs.pvName (agent pods mount the share inline)."
  }
}

run "invalid_nfs_pv_name_rejected" {
  command = plan

  variables {
    nfs = {
      server  = "192.0.2.10"
      export  = "/scion/tfha-gke-h3"
      pv_name = "Bad_Name"
    }
  }

  expect_failures = [var.nfs]
}

run "relative_nfs_mount_root_rejected" {
  command = plan

  variables {
    nfs_mount_root = "mnt/scion-nfs"
  }

  expect_failures = [var.nfs_mount_root]
}

run "unclean_nfs_mount_root_rejected" {
  command = plan

  variables {
    nfs_mount_root = "/mnt/../scion-nfs"
  }

  expect_failures = [var.nfs_mount_root]
}

run "absolute_nfs_subpath_root_rejected" {
  command = plan

  variables {
    nfs_subpath_root = "/projects"
  }

  expect_failures = [var.nfs_subpath_root]
}

run "unclean_nfs_subpath_root_rejected" {
  command = plan

  variables {
    nfs_subpath_root = "projects/./x"
  }

  expect_failures = [var.nfs_subpath_root]
}

# The chart refuses root for the hub's uid and gid.
run "root_hub_uid_rejected" {
  command = plan

  variables {
    hub_run_as_uid = 0
  }

  expect_failures = [var.hub_run_as_uid]
}

run "root_hub_gid_rejected" {
  command = plan

  variables {
    hub_run_as_gid = 0
  }

  expect_failures = [var.hub_run_as_gid]
}

# The chart's CI renders deploy/helm/scion-hub/ci/values-terraform-hub-gke.yaml
# as "the values Terraform generates". This run plans with that fixture's
# placeholder inputs and requires chart_values to equal the fixture exactly
# (minus database.password, which goes through set_sensitive), so the fixture
# cannot silently drift from what this module hands Helm.
run "chart_ci_fixture_matches_chart_values" {
  command = plan

  variables {
    project_id           = "example-project"
    public_url           = "https://tfha-gke-h3.example.com"
    image_repository     = "us-central1-docker.pkg.dev/example-project/example-repo/scion-hub-gke"
    image_digest         = "sha256:feedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedface"
    hub_sa_email         = "tfha-gke-h3-hub@example-project.iam.gserviceaccount.com"
    agent_sa_email       = "tfha-gke-h3-agent@example-project.iam.gserviceaccount.com"
    transport_sa_email   = "tfha-gke-h3-transport@example-project.iam.gserviceaccount.com"
    image_registry       = "us-central1-docker.pkg.dev/example-project/example-repo"
    sql_connection_name  = "example-project:us-central1:tfha-pg"
    iap_oauth_client_id  = "123456789-placeholder.apps.googleusercontent.com"
    admin_emails         = ["admin@example.com"]
    db_password_rotation = "2026-10-06"
    nfs = {
      server  = "nfs.example.com"
      export  = "/example-export/tfha-gke-h3"
      pv_name = "tfha-gke-h3-nfs"
    }
  }

  assert {
    condition = jsonencode(output.chart_values) == jsonencode(merge(
      yamldecode(file("${path.module}/../../../helm/scion-hub/ci/values-terraform-hub-gke.yaml")),
      {
        database = {
          for k, v in yamldecode(file("${path.module}/../../../helm/scion-hub/ci/values-terraform-hub-gke.yaml")).database :
          k => v if k != "password"
        }
      },
    ))
    error_message = "deploy/helm/scion-hub/ci/values-terraform-hub-gke.yaml no longer matches chart_values; update the fixture with the module."
  }
}

run "multi_replica_in_process_provisions_conduit_tls_only" {
  command = plan

  variables {
    project_id           = "example-project"
    public_url           = "https://tfha-gke-h3.example.com"
    image_repository     = "us-central1-docker.pkg.dev/example-project/example-repo/scion-hub-gke"
    image_digest         = "sha256:feedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedface"
    hub_sa_email         = "tfha-gke-h3-hub@example-project.iam.gserviceaccount.com"
    agent_sa_email       = "tfha-gke-h3-agent@example-project.iam.gserviceaccount.com"
    transport_sa_email   = "tfha-gke-h3-transport@example-project.iam.gserviceaccount.com"
    image_registry       = "us-central1-docker.pkg.dev/example-project/example-repo"
    sql_connection_name  = "example-project:us-central1:tfha-pg"
    iap_oauth_client_id  = "123456789-placeholder.apps.googleusercontent.com"
    admin_emails         = ["admin@example.com"]
    db_password_rotation = "2026-10-06"
    nfs = {
      server  = "nfs.example.com"
      export  = "/example-export/tfha-gke-h3"
      pv_name = "tfha-gke-h3-nfs"
    }
    hub_replica_count = 2
    enable_hub_pdb    = true
  }

  assert {
    condition = (
      output.chart_values.replicaCount == 2 &&
      output.chart_values.hub.pdb.enabled == true &&
      length(kubernetes_secret_v1.conduit_tls) == 1 &&
      output.chart_values.conduit.internalTls.enabled == true &&
      output.chart_values.conduit.internalTls.existingSecret == "tfha-gke-h3-conduit-tls" &&
      output.chart_values.conduit.internalTls.serverName == "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc" &&
      !contains(keys(output.chart_values), "relay")
    )
    error_message = "multi-replica in_process mode must provision conduit_tls, set replicaCount=2 and hub.pdb.enabled=true, and create no external relay resources."
  }

  assert {
    condition = jsonencode(output.chart_values) == jsonencode(merge(
      yamldecode(file("${path.module}/../../../helm/scion-hub/ci/values-terraform-hub-gke-multi.yaml")),
      {
        database = {
          for k, v in yamldecode(file("${path.module}/../../../helm/scion-hub/ci/values-terraform-hub-gke-multi.yaml")).database :
          k => v if k != "password"
        }
      },
    ))
    error_message = "deploy/helm/scion-hub/ci/values-terraform-hub-gke-multi.yaml no longer matches chart_values; update the fixture with the module."
  }
}

run "external_relay_ha_provisions_tls_peer_secret_and_relay_values" {
  command = plan

  variables {
    project_id           = "example-project"
    public_url           = "https://tfha-gke-h3.example.com"
    image_repository     = "us-central1-docker.pkg.dev/example-project/example-repo/scion-hub-gke"
    image_digest         = "sha256:feedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedface"
    hub_sa_email         = "tfha-gke-h3-hub@example-project.iam.gserviceaccount.com"
    agent_sa_email       = "tfha-gke-h3-agent@example-project.iam.gserviceaccount.com"
    transport_sa_email   = "tfha-gke-h3-transport@example-project.iam.gserviceaccount.com"
    image_registry       = "us-central1-docker.pkg.dev/example-project/example-repo"
    sql_connection_name  = "example-project:us-central1:tfha-pg"
    iap_oauth_client_id  = "123456789-placeholder.apps.googleusercontent.com"
    admin_emails         = ["admin@example.com"]
    db_password_rotation = "2026-10-06"
    nfs = {
      server  = "nfs.example.com"
      export  = "/example-export/tfha-gke-h3"
      pv_name = "tfha-gke-h3-nfs"
    }
    hub_replica_count            = 2
    conduit_relay_mode           = "external"
    relay_replica_count          = 3
    enable_hub_pdb               = true
    enable_relay_pdb             = true
    relay_sa_email               = "tfha-gke-h3-relay@example-project.iam.gserviceaccount.com"
    relay_db_user                = "tfha-gke-h3-relay"
    conduit_tls_secret_name      = "tfha-gke-h3-conduit-tls-hub"
    conduit_peer_secret_name     = "tfha-gke-h3-conduit-peer"
    conduit_peer_secret_checksum = "0270da4daac514f30bece5788a87ad7b800f59476d0d7e6f70d4b61fbc4f5e9e"
  }

  assert {
    condition = (
      length(kubernetes_secret_v1.conduit_tls) == 0 &&
      random_password.session[0].length == 64 &&
      output.chart_values.conduit.relayMode == "external" &&
      output.chart_values.conduit.peerAuth == "hmac" &&
      output.chart_values.conduit.existingPeerSecret == "tfha-gke-h3-conduit-peer" &&
      output.chart_values.conduit.peerSecretChecksum == "0270da4daac514f30bece5788a87ad7b800f59476d0d7e6f70d4b61fbc4f5e9e" &&
      output.chart_values.conduit.internalTls.existingSecret == "tfha-gke-h3-conduit-tls-hub" &&
      output.chart_values.database.relayRole == "tfha-gke-h3-relay" &&
      output.chart_values.relay.enabled == false
    )
    error_message = "external relay mode with split chart must wire conduit-pki secrets, database.relayRole, and relay.enabled=false without creating inline TLS/peer secrets."
  }

  assert {
    condition = jsonencode(output.chart_values) == jsonencode(merge(
      yamldecode(file("${path.module}/../../../helm/scion-hub/ci/values-terraform-hub-gke-external.yaml")),
      {
        database = {
          for k, v in yamldecode(file("${path.module}/../../../helm/scion-hub/ci/values-terraform-hub-gke-external.yaml")).database :
          k => v if k != "password"
        }
      },
    ))
    error_message = "deploy/helm/scion-hub/ci/values-terraform-hub-gke-external.yaml no longer matches chart_values; update the fixture with the module."
  }
}

run "hub_pdb_with_single_replica_is_rejected" {
  command = plan

  variables {
    hub_replica_count = 1
    enable_hub_pdb    = true
  }

  expect_failures = [var.enable_hub_pdb]
}

run "hub_pdb_explicitly_false_for_multi_replica_when_disabled" {
  command = plan

  variables {
    hub_replica_count = 2
    enable_hub_pdb    = false
  }

  assert {
    condition     = output.chart_values.hub.pdb.enabled == false
    error_message = "enable_hub_pdb = false with hub_replica_count > 1 must explicitly pass hub.pdb.enabled = false to override chart default \"auto\"."
  }
}

run "inline_relay_pdb_explicitly_false_for_multi_replica_when_disabled" {
  command = plan

  variables {
    hub_replica_count   = 2
    conduit_relay_mode  = "external"
    manage_inline_relay = true
    relay_replica_count = 2
    enable_hub_pdb      = false
    enable_relay_pdb    = false
  }

  assert {
    condition     = output.chart_values.hub.pdb.enabled == false && output.chart_values.relay.pdb.enabled == false
    error_message = "enable_relay_pdb = false with inline relay_replica_count > 1 must explicitly pass relay.pdb.enabled = false to override chart default \"auto\"."
  }
}

run "relay_pdb_without_external_mode_is_rejected" {
  command = plan

  variables {
    conduit_relay_mode = "in_process"
    enable_relay_pdb   = true
  }

  expect_failures = [var.enable_relay_pdb]
}

run "relay_pdb_with_single_relay_replica_is_rejected" {
  command = plan

  variables {
    conduit_relay_mode  = "external"
    relay_replica_count = 1
    enable_relay_pdb    = true
  }

  expect_failures = [var.enable_relay_pdb]
}

run "public_ingress_url_reaches_the_chart" {
  command = plan

  variables {
    public_ingress_url = "https://public.example.com"
  }

  assert {
    condition     = output.chart_values.hub.publicIngress.url == "https://public.example.com"
    error_message = "public_ingress_url must reach chart_values.hub.publicIngress.url when set."
  }
}

run "public_ingress_url_with_path_rejected" {
  command = plan

  variables {
    public_ingress_url = "https://public.example.com/hooks"
  }

  expect_failures = [var.public_ingress_url]
}

run "nfs_homes_reaches_the_chart" {
  command = plan

  variables {
    nfs_homes = "nfs"
    nfs_homes_options = {
      leaf                     = "broker"
      stop_grace_seconds       = 40
      termination_wait_seconds = 20
      skeleton_max_bytes       = 134217728
    }
  }

  assert {
    condition = (
      output.chart_values.workspaceStorage.nfs.homes == "nfs" &&
      output.chart_values.workspaceStorage.nfs.homesOptions.leaf == "broker" &&
      output.chart_values.workspaceStorage.nfs.homesOptions.stopGraceSeconds == 40 &&
      output.chart_values.workspaceStorage.nfs.homesOptions.terminationWaitSeconds == 20 &&
      output.chart_values.workspaceStorage.nfs.homesOptions.skeletonMaxBytes == 134217728
    )
    error_message = "nfs_homes and nfs_homes_options must reach chart_values.workspaceStorage.nfs when nfs_homes is nfs."
  }
}

run "nfs_homes_without_pv_name_rejected" {
  command = plan

  variables {
    nfs = {
      server  = "192.0.2.10"
      export  = "/scion/tfha-gke-h3"
      pv_name = ""
    }
    nfs_homes = "nfs"
  }

  expect_failures = [var.nfs_homes]
}

run "nfs_homes_options_while_local_rejected" {
  command = plan

  variables {
    nfs_homes = "local"
    nfs_homes_options = {
      leaf = "broker"
    }
  }

  expect_failures = [var.nfs_homes_options]
}
