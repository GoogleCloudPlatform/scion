# Plan-mode coverage for configurations/hub-gke: the whole root composes and
# plans for a brand-new GKE hub on (mocked) shared infra, fully offline.
# mock_provider replaces google, kubernetes, helm and random with
# schema-driven fakes that never call an API.
#
# What this does NOT prove: that GCP accepts the LB/IAP resources, that the
# NEG controller creates the NEGs before the apply reads them (a mocked data
# source always "exists"), that the chart renders with these values (the
# chart's own helm-template checks, plus a manual render recorded in the
# change, cover that), or that the hub boots. Those are the operator's
# live checks.

mock_provider "google" {}
mock_provider "kubernetes" {}
mock_provider "helm" {}
mock_provider "http" {}
mock_provider "random" {}
mock_provider "tls" {}

variables {
  project_id        = "tfha-test-project"
  region            = "us-central1"
  zone              = "us-central1-a"
  shared_prefix     = "tfha"
  shared_share_name = "scion"

  hub_name     = "tfha-gke-h3"
  state_prefix = "tfha/hubs/tfha-gke-h3"
  hostname     = "tfha-gke-h3.example.com"

  # Obviously fake: the variable has no default, and no registry has this digest.
  hub_image_digest = "sha256:feedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedface"

  iap_oauth_client_id = "123456789-abc.apps.googleusercontent.com"
  iap_members         = ["group:team@example.com"]
  admin_emails        = ["admin@example.com"]
}

# Same pins as configurations/hub's test: values that feed validations or
# asserted strings, and repeated blocks the mock cannot synthesize.
# name/email too: the targeted apply run below applies against the mock,
# and the provider validates service_account_id's format even then.
override_resource {
  target = module.hub_identity.google_service_account.hub
  values = {
    unique_id = "115656325337183068810"
    name      = "projects/tfha-test-project/serviceAccounts/tfha-gke-h3-hub@tfha-test-project.iam.gserviceaccount.com"
    email     = "tfha-gke-h3-hub@tfha-test-project.iam.gserviceaccount.com"
  }
}

override_resource {
  target = module.hub_identity.google_service_account.transport
  values = {
    name  = "projects/tfha-test-project/serviceAccounts/tfha-gke-h3-transport@tfha-test-project.iam.gserviceaccount.com"
    email = "tfha-gke-h3-transport@tfha-test-project.iam.gserviceaccount.com"
  }
}

override_resource {
  target = module.hub_identity.google_service_account.agent
  values = {
    name  = "projects/tfha-test-project/serviceAccounts/tfha-gke-h3-agent@tfha-test-project.iam.gserviceaccount.com"
    email = "tfha-gke-h3-agent@tfha-test-project.iam.gserviceaccount.com"
  }
}

override_resource {
  target = module.hub_lb.google_compute_backend_service.this
  values = {
    generated_id = 4242424242
  }
}

override_data {
  target = module.shared_lookup.data.google_project.this
  values = {
    number = "123456789012"
  }
}

override_data {
  target = module.shared_lookup.data.google_artifact_registry_repository.scion
  values = {
    registry_uri = "us-central1-docker.pkg.dev/tfha-test-project/tfha-scion"
  }
}

override_data {
  target = module.shared_lookup.data.google_sql_database_instance.this
  values = {
    name            = "tfha-pg"
    connection_name = "tfha-test-project:us-central1:tfha-pg"
  }
}

override_data {
  target = module.shared_lookup.data.google_filestore_instance.this
  values = {
    networks = [
      {
        ip_addresses      = ["10.0.0.2"]
        network           = "tfha-vpc"
        modes             = ["MODE_IPV4"]
        reserved_ip_range = "10.0.0.0/29"
        connect_mode      = "DIRECT_PEERING"
      }
    ]
  }
}

override_data {
  target = module.shared_lookup.data.google_container_cluster.this
  values = {
    name     = "tfha-agents"
    location = "us-central1"
    master_auth = [
      {
        cluster_ca_certificate = "bW9jay1jYS1jZXJ0"
        client_certificate     = ""
        client_key             = ""
      }
    ]
  }
}

override_data {
  target = data.google_container_cluster.agents
  values = {
    name           = "tfha-agents"
    node_locations = ["us-central1-c", "us-central1-a", "us-central1-b"]
    # Exactly the minimum for the NEG annotation's "zones" field.
    master_version = "1.36.2-gke.3104000"
    ip_allocation_policy = [
      {
        cluster_ipv4_cidr_block = "10.64.0.0/14"
      }
    ]
  }
}

override_data {
  target = data.http.shared_health_check[0]
  values = {
    status_code   = 200
    response_body = "{\"name\":\"tfha-allow-lb-hc\",\"disabled\":false,\"allowed\":[{\"IPProtocol\":\"tcp\",\"ports\":[\"8080\"]}]}"
  }
}

run "fresh_gke_hub_plans_clean" {
  command = plan

  # Front-door contract outputs.
  assert {
    condition     = output.public_url == "https://tfha-gke-h3.example.com"
    error_message = "public_url must be https://<hostname>."
  }

  assert {
    condition     = output.chart_values.hub.baseUrl == output.public_url
    error_message = "the chart's hub.baseUrl must be the front's public_url."
  }

  assert {
    condition     = output.dns_record.name == "tfha-gke-h3.example.com" && output.dns_record.type == "A"
    error_message = "dns_record must be an A record for the hostname."
  }

  # The LB's load-bearing settings.
  assert {
    condition     = output.backend_service.timeout_sec == 86400
    error_message = "backend timeout_sec must be 86400."
  }

  assert {
    condition     = output.backend_service.health_check_path == "/readyz" && output.backend_service.health_check_port == 8080
    error_message = "health check must be HTTP /readyz on the pod port."
  }

  assert {
    condition     = output.neg_zones == tolist(["us-central1-a", "us-central1-b", "us-central1-c"])
    error_message = "NEG zones must come from the cluster's node_locations."
  }

  # The zones the front door reads are exactly the zones the NEG Service
  # asks the controller to pre-provision.
  assert {
    condition     = tolist(jsondecode(module.hub_gke.neg_annotation).zones) == output.neg_zones
    error_message = "the NEG annotation's zones must be the zones hub-lb reads NEGs from."
  }

  assert {
    condition     = module.hub_lb.neg_zones_read == output.neg_zones
    error_message = "hub-lb must read one NEG per neg_zones zone."
  }

  # Shared-infra owns the health-check firewall rule by default; hub-gke does
  # not create a per-hub duplicate unless opted into, and verifies the shared
  # rule exists at plan time before omitting its own.
  assert {
    condition     = module.hub_lb.firewall_destination_ranges == null
    error_message = "per-hub health-check firewall must be off by default (shared-infra owns <prefix>-allow-lb-hc)."
  }

  assert {
    condition = (
      length(data.http.shared_health_check) == 1 &&
      data.http.shared_health_check[0].url == "https://compute.googleapis.com/compute/v1/projects/tfha-test-project/global/firewalls/tfha-allow-lb-hc"
    )
    error_message = "hub-gke must look up <shared_prefix>-allow-lb-hc at plan time when create_health_check_firewall is false."
  }

  # The hub release.
  assert {
    condition     = output.hub_installed
    error_message = "with iap_oauth_client_id set the hub must be installed."
  }

  assert {
    condition     = output.hub_image == "us-central1-docker.pkg.dev/tfha-test-project/tfha-scion/scion-hub-gke@sha256:feedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedface"
    error_message = "hub image must be <AR repo>/scion-hub-gke pinned by hub_image_digest."
  }

  assert {
    condition     = !contains(keys(output.chart_values.image), "tag")
    error_message = "the hub image must carry no tag."
  }

  assert {
    condition     = output.chart_values.database.auth == "password" && output.chart_values.database.driver == "postgres"
    error_message = "database must be postgres with auth=password."
  }

  assert {
    condition = (
      output.chart_values.database.name == "tfha_gke_h3" &&
      output.chart_values.database.user == "tfha-gke-h3" &&
      output.chart_values.cloudsql.instanceConnectionName == "tfha-test-project:us-central1:tfha-pg"
    )
    error_message = "database name/user and the Cloud SQL connection must come from cloudsql-database and shared-lookup."
  }

  assert {
    condition     = output.chart_values.cloudsql.privateIp == true
    error_message = "chart_values.cloudsql.privateIp must be true: the Cloud SQL instance has no public IP, so the proxy must connect over the private IP."
  }

  assert {
    condition = (
      output.chart_values.serviceAccount.name == "scion-hub" &&
      output.chart_values.runtime.namespace == "tfha-gke-h3" &&
      output.chart_values.runtime.gke == false &&
      contains(keys(output.chart_values.runtime), "gcpServiceAccount") &&
      output.hub_namespace == "tfha-gke-h3-system" &&
      output.chart_values.agents.imageRegistry == "us-central1-docker.pkg.dev/tfha-test-project/tfha-scion"
    )
    error_message = "KSA, namespaces, runtime.gke, runtime.gcpServiceAccount and agent image registry are not as designed."
  }

  # Workspace share: the hub mounts and advertises exactly the share
  # agent_runtime_k8s built.
  assert {
    condition = (
      output.chart_values.workspaceStorage.nfs.enabled &&
      output.chart_values.workspaceStorage.nfs.shareId == var.hub_name &&
      output.chart_values.workspaceStorage.nfs.export == module.agent_runtime_k8s.nfs_export &&
      output.chart_values.workspaceStorage.nfs.export == "/scion/tfha-gke-h3" &&
      output.chart_values.workspaceStorage.nfs.server == "10.0.0.2" &&
      output.chart_values.workspaceStorage.nfs.pvName == module.agent_runtime_k8s.pvc_name &&
      output.chart_values.workspaceStorage.nfs.subpathRoot == "projects"
    )
    error_message = "workspaceStorage.nfs must use shareId = hub_name, the agent-runtime export and claim, and the shared Filestore server."
  }

  assert {
    condition     = try(output.chart_values.config.extra.server.workspace_storage, null) == null
    error_message = "config.extra must not carry server.workspace_storage."
  }

  assert {
    condition     = try(output.chart_values.config.extra.server.project_storage, null) == null
    error_message = "config.extra must not carry server.project_storage; the chart renders it from workspaceStorage.nfs."
  }

  assert {
    condition = output.nfs_workspace == {
      share_id   = "tfha-gke-h3"
      export     = "/scion/tfha-gke-h3"
      pv_name    = "tfha-gke-h3-nfs"
      mount_path = "/mnt/scion-nfs/tfha-gke-h3"
    }
    error_message = "nfs_workspace must report shareId = hub_name, the agent-runtime export and claim, and mount_path <mount_root>/<share_id>."
  }

  assert {
    condition = (
      module.agent_runtime_k8s.nfs_owner.uid == 1000 &&
      module.agent_runtime_k8s.nfs_owner.gid == 1000 &&
      output.chart_values.hub.securityContext.runAsUser == 1000 &&
      output.chart_values.hub.securityContext.runAsGroup == 1000
    )
    error_message = "by default the export owner and the hub's runAsUser/runAsGroup must both be 1000:1000."
  }

  # RBAC is owned by the chart, not agent-runtime-k8s.
  assert {
    condition     = output.hub_rbac_created_by_terraform == false
    error_message = "create_hub_rbac must be false for hub-gke: the chart owns the hub's RBAC."
  }

  # Defaults add nothing: no test-runner module, null outputs, and no
  # test-identities chart value.
  assert {
    condition     = length(module.hub_test_runner) == 0
    error_message = "test_runner defaults to disabled and must create nothing."
  }

  assert {
    condition = (
      output.test_runner_uat_email == null &&
      output.test_runner_uat_unique_id == null &&
      output.test_runner_issuer_email == null &&
      output.test_runner_issuer_unique_id == null
    )
    error_message = "test-runner outputs must be null while test_runner is disabled."
  }

  assert {
    condition     = !contains(keys(output.chart_values.hub), "testIdentities") && !contains(keys(output.chart_values.hub), "hubClass")
    error_message = "test_identities_enabled defaults to false and must leave hub.testIdentities and hub.hubClass out of the chart values."
  }

  # hub_sa_minting is opt-in: by default no project-wide serviceAccountAdmin
  # grant exists, so existing hubs plan unchanged after upgrading.
  assert {
    condition     = module.hub_identity.hub_sa_minting_enabled == false
    error_message = "hub_sa_minting must default to off: no serviceAccountAdmin grant for the hub SA."
  }
}

# hub_sa_minting = true reaches hub-identity: exactly one serviceAccountAdmin
# grant is planned for the hub SA. hub_sa_minting_enabled is
# length(google_project_iam_member.hub_sa_minting) == 1, so true means exactly
# one grant (a root test cannot read the child module's resources directly).
run "hub_sa_minting_opt_in_reaches_hub_identity" {
  command = plan

  variables {
    hub_sa_minting = true
  }

  assert {
    condition     = module.hub_identity.hub_sa_minting_enabled == true
    error_message = "hub_sa_minting = true must be passed through to hub-identity and plan exactly one serviceAccountAdmin grant."
  }
}

# iap_audience depends on the backend service's generated_id, unknown in
# plan mode under Terraform 1.9. This run applies against the MOCK
# providers only (no API calls), targeted at the Helm release, which pulls
# in the whole chain the B1 ordering relies on: NEG Service -> NEG reads ->
# backend service -> release. The target leaves out the global address,
# whose prevent_destroy would otherwise fail the test's own teardown.
run "front_contract_reaches_the_chart" {
  command = apply

  plan_options {
    target = [module.hub_gke.helm_release.hub]
  }

  assert {
    condition     = output.iap_audience == "/projects/123456789012/global/backendServices/4242424242"
    error_message = "iap_audience must be /projects/<number>/global/backendServices/<numeric id>."
  }

  assert {
    condition     = output.chart_values.auth.proxy.iap.audience == output.iap_audience
    error_message = "the chart's auth.proxy.iap.audience must be the front's iap_audience."
  }
}

run "no_client_id_skips_only_the_hub" {
  command = plan

  variables {
    iap_oauth_client_id = null
  }

  # The copied check warns on an unset client ID.
  expect_failures = [check.transport_audience_configured]

  assert {
    condition     = output.hub_installed == false
    error_message = "with no client ID, hub_installed must be false (helm_release skipped)."
  }

  # The LB, IAP and NEG path are still built on the first apply.
  assert {
    condition     = output.public_url == "https://tfha-gke-h3.example.com" && output.backend_service.timeout_sec == 86400
    error_message = "the front door must still be planned without a client ID."
  }
}

run "hub_name_must_match_state_prefix" {
  command = plan

  variables {
    state_prefix = "tfha/hubs/tfha-other"
  }

  expect_failures = [var.hub_name]
}

# Older than 1.36.2-gke.3104000 in the last field only. A string comparison
# would pass "1.36.2-gke.999999" (it sorts after "...3104000"); the numeric
# compare must not.
run "old_gke_build_fails_plan" {
  command = plan

  override_data {
    target = data.google_container_cluster.agents
    values = {
      name           = "tfha-agents"
      node_locations = ["us-central1-a"]
      master_version = "1.36.2-gke.999999"
      ip_allocation_policy = [
        {
          cluster_ipv4_cidr_block = "10.64.0.0/14"
        }
      ]
    }
  }

  expect_failures = [data.google_container_cluster.agents]
}

# Minor 9 < 36 numerically, though "9" sorts after "3" as a string.
run "old_gke_minor_fails_plan" {
  command = plan

  override_data {
    target = data.google_container_cluster.agents
    values = {
      name           = "tfha-agents"
      node_locations = ["us-central1-a"]
      master_version = "1.9.10-gke.9999999"
      ip_allocation_policy = [
        {
          cluster_ipv4_cidr_block = "10.64.0.0/14"
        }
      ]
    }
  }

  expect_failures = [data.google_container_cluster.agents]
}

run "unparseable_gke_version_fails_plan" {
  command = plan

  override_data {
    target = data.google_container_cluster.agents
    values = {
      name           = "tfha-agents"
      node_locations = ["us-central1-a"]
      master_version = "latest"
      ip_allocation_policy = [
        {
          cluster_ipv4_cidr_block = "10.64.0.0/14"
        }
      ]
    }
  }

  expect_failures = [data.google_container_cluster.agents]
}

# Newer in an earlier field with a smaller later field: 1.37.0-gke.1 passes.
run "newer_gke_minor_passes" {
  command = plan

  override_data {
    target = data.google_container_cluster.agents
    values = {
      name           = "tfha-agents"
      node_locations = ["us-central1-a"]
      master_version = "1.37.0-gke.1"
      ip_allocation_policy = [
        {
          cluster_ipv4_cidr_block = "10.64.0.0/14"
        }
      ]
    }
  }

  assert {
    condition     = output.neg_zones == tolist(["us-central1-a"])
    error_message = "a newer control plane must plan cleanly."
  }
}

# nfs_uid/nfs_gid reach both the export owner (agent_runtime_k8s) and the
# hub's runAsUser/runAsGroup (hub_gke).
run "nfs_ids_reach_both_modules" {
  command = plan

  variables {
    nfs_uid = 2001
    nfs_gid = 2002
  }

  assert {
    condition = (
      module.agent_runtime_k8s.nfs_owner.uid == 2001 &&
      module.agent_runtime_k8s.nfs_owner.gid == 2002 &&
      output.chart_values.hub.securityContext.runAsUser == 2001 &&
      output.chart_values.hub.securityContext.runAsGroup == 2002
    )
    error_message = "nfs_uid/nfs_gid must set both agent_runtime_k8s's export owner and hub_gke's runAsUser/runAsGroup."
  }
}

# The agent-runtime outputs stand in for a wiring that went wrong; the real
# module derives all of them from hub_name and share_path. An empty server or
# a relative export never reaches these preconditions: hub-gke's nfs variable
# validations refuse them first, and modules/hub-gke/tests covers those.
run "share_id_not_agent_namespace_fails_plan" {
  command = plan

  override_module {
    target = module.agent_runtime_k8s
    outputs = {
      namespace        = "tfha-other"
      pv_name          = "tfha-gke-h3-nfs"
      pvc_name         = "tfha-gke-h3-nfs"
      nfs_export       = "/scion/tfha-gke-h3"
      nfs_init_job_id  = "tfha-other/tfha-other-nfs-init-x"
      hub_rbac_created = false
      nfs_owner        = { uid = 1000, gid = 1000 }
    }
  }

  expect_failures = [output.nfs_workspace]
}

run "share_id_not_export_segment_fails_plan" {
  command = plan

  override_module {
    target = module.agent_runtime_k8s
    outputs = {
      namespace        = "tfha-gke-h3"
      pv_name          = "tfha-gke-h3-nfs"
      pvc_name         = "tfha-gke-h3-nfs"
      nfs_export       = "/scion/tfha-other"
      nfs_init_job_id  = "tfha-gke-h3/tfha-gke-h3-nfs-init-x"
      hub_rbac_created = false
      nfs_owner        = { uid = 1000, gid = 1000 }
    }
  }

  expect_failures = [output.nfs_workspace]
}

run "claim_not_share_id_derived_fails_plan" {
  command = plan

  override_module {
    target = module.agent_runtime_k8s
    outputs = {
      namespace        = "tfha-gke-h3"
      pv_name          = "tfha-other-nfs"
      pvc_name         = "tfha-other-nfs"
      nfs_export       = "/scion/tfha-gke-h3"
      nfs_init_job_id  = "tfha-gke-h3/tfha-gke-h3-nfs-init-x"
      hub_rbac_created = false
      nfs_owner        = { uid = 1000, gid = 1000 }
    }
  }

  expect_failures = [output.nfs_workspace]
}

# The claim agent pods mount (pv_name, which hub-gke renders as pvName) is not
# the claim agent_runtime_k8s created (pvc_name), though pvc_name itself is
# "<shareId>-nfs".
run "pv_name_not_claim_fails_plan" {
  command = plan

  override_module {
    target = module.agent_runtime_k8s
    outputs = {
      namespace        = "tfha-gke-h3"
      pv_name          = "tfha-other-nfs"
      pvc_name         = "tfha-gke-h3-nfs"
      nfs_export       = "/scion/tfha-gke-h3"
      nfs_init_job_id  = "tfha-gke-h3/tfha-gke-h3-nfs-init-x"
      hub_rbac_created = false
      nfs_owner        = { uid = 1000, gid = 1000 }
    }
  }

  expect_failures = [output.nfs_workspace]
}

# --- Test-runner identities (modules/hub-test-runner) ---
#
# All emails are fake. Override targets carry the [0] instance key: overrides
# match the module instance's address, and an unkeyed target does not match
# a counted module. Each enabled run overrides the module's IAM-policy read
# with an iamcredentials DATA_READ audit config; the precondition itself is
# covered by the module's own tests (a child module's precondition cannot be
# named in a root test's expect_failures). For the same reason the
# impersonator validations, which live only in the module, are tested there.

run "test_runner_enabled_adds_the_module" {
  command = plan

  variables {
    test_runner = {
      enabled       = true
      impersonators = ["serviceAccount:orchestrator@example-project.iam.gserviceaccount.com"]
    }
  }

  override_data {
    target = module.hub_test_runner[0].data.google_project_iam_policy.this
    values = {
      policy_data = "{\"auditConfigs\":[{\"service\":\"iamcredentials.googleapis.com\",\"auditLogConfigs\":[{\"logType\":\"DATA_READ\"}]}]}"
    }
  }

  assert {
    condition     = length(module.hub_test_runner) == 1
    error_message = "test_runner.enabled must create the module once."
  }

  # Role and scope only: each grant's account is derived from the accounts'
  # computed name and email, resolved in test_runner_outputs_pass_through.
  assert {
    condition = [for g in module.hub_test_runner[0].iam_grants : "${g.role}|${g.resource}"] == [
      "roles/iam.serviceAccountOpenIdTokenCreator|service_account",
      "roles/iam.serviceAccountOpenIdTokenCreator|service_account",
      "roles/iap.httpsResourceAccessor|backend_service:tfha-gke-h3-hub-backend",
    ]
    error_message = "the module must grant token creation twice and IAP on this hub's backend service."
  }

  assert {
    condition     = !module.hub_test_runner[0].alerts_enabled
    error_message = "no alert objects without notification channels."
  }

  # Enabling test-runner identities does not by itself turn on test identities.
  assert {
    condition     = !contains(keys(output.chart_values.hub), "testIdentities")
    error_message = "test_runner must not change the chart values."
  }
}

run "test_runner_alerts_with_channels" {
  command = plan

  variables {
    test_runner = {
      enabled                     = true
      impersonators               = ["serviceAccount:orchestrator@example-project.iam.gserviceaccount.com"]
      alert_notification_channels = ["projects/example-project/notificationChannels/1234567890"]
    }
  }

  override_data {
    target = module.hub_test_runner[0].data.google_project_iam_policy.this
    values = {
      policy_data = "{\"auditConfigs\":[{\"service\":\"allServices\",\"auditLogConfigs\":[{\"logType\":\"DATA_READ\"}]}]}"
    }
  }

  assert {
    condition     = module.hub_test_runner[0].alerts_enabled
    error_message = "notification channels must create the alert objects."
  }
}

# Against the MOCK providers only, targeted at the module: resolves the
# accounts' computed email and unique_id so the pass-through outputs can be
# checked. The target leaves out the global address (prevent_destroy).
run "test_runner_outputs_pass_through" {
  command = apply

  plan_options {
    target = [module.hub_test_runner]
  }

  variables {
    test_runner = {
      enabled       = true
      impersonators = ["serviceAccount:orchestrator@example-project.iam.gserviceaccount.com"]
    }
  }

  override_data {
    target = module.hub_test_runner[0].data.google_project_iam_policy.this
    values = {
      policy_data = "{\"auditConfigs\":[{\"service\":\"iamcredentials.googleapis.com\",\"auditLogConfigs\":[{\"logType\":\"DATA_READ\"}]}]}"
    }
  }

  override_resource {
    target = module.hub_test_runner[0].google_service_account.uat
    values = {
      name      = "projects/tfha-test-project/serviceAccounts/tfha-gke-h3-uat@tfha-test-project.iam.gserviceaccount.com"
      email     = "tfha-gke-h3-uat@tfha-test-project.iam.gserviceaccount.com"
      unique_id = "100000000000000000001"
    }
  }

  override_resource {
    target = module.hub_test_runner[0].google_service_account.issuer
    values = {
      name      = "projects/tfha-test-project/serviceAccounts/tfha-gke-h3-issuer@tfha-test-project.iam.gserviceaccount.com"
      email     = "tfha-gke-h3-issuer@tfha-test-project.iam.gserviceaccount.com"
      unique_id = "100000000000000000002"
    }
  }

  assert {
    condition = (
      output.test_runner_uat_email == "tfha-gke-h3-uat@tfha-test-project.iam.gserviceaccount.com" &&
      output.test_runner_uat_unique_id == "100000000000000000001" &&
      output.test_runner_issuer_email == "tfha-gke-h3-issuer@tfha-test-project.iam.gserviceaccount.com" &&
      output.test_runner_issuer_unique_id == "100000000000000000002"
    )
    error_message = "the root must pass through both accounts' email and unique_id."
  }

  # account comes from each grant resource (token-creator: service_account_id;
  # IAP: member), so this proves the IAP grant is for -uat only.
  assert {
    condition = [for g in module.hub_test_runner[0].iam_grants : "${g.account}|${g.role}|${g.resource}"] == [
      "uat|roles/iam.serviceAccountOpenIdTokenCreator|service_account",
      "issuer|roles/iam.serviceAccountOpenIdTokenCreator|service_account",
      "uat|roles/iap.httpsResourceAccessor|backend_service:tfha-gke-h3-hub-backend",
    ]
    error_message = "the module must grant token creation on both accounts and IAP on this hub's backend service for -uat only."
  }
}

# --- Test identities chart value ---

run "test_identities_enabled_reaches_the_chart" {
  command = plan

  variables {
    test_identities_enabled = true
  }

  assert {
    condition     = output.chart_values.hub.hubClass == "test" && output.chart_values.hub.testIdentities.enabled == true
    error_message = "test_identities_enabled = true must set the chart's hub.hubClass and hub.testIdentities.enabled."
  }

  assert {
    condition     = length(module.hub_test_runner) == 0
    error_message = "test identities alone must not create test-runner identities."
  }
}

# --- Multi-replica HA + Separate Conduit Relay ---

run "in_process_default_unchanged_creates_zero_pki_or_relay_resources" {
  command = plan

  assert {
    condition = (
      output.conduit_server_name == null &&
      output.relay_chart_values == null &&
      output.relay_release_name == null &&
      module.conduit_pki.hub_tls_secret_name == null &&
      module.conduit_pki.relay_tls_secret_name == null &&
      module.conduit_pki.peer_secret_name == null &&
      length(module.relay_gke) == 0 &&
      !contains(keys(output.chart_values), "conduit") &&
      !contains(keys(output.chart_values), "relay")
    )
    error_message = "default in_process single-replica hub must create zero conduit-pki or relay-gke resources and leave scion-hub chart_values unchanged."
  }
}

run "multi_replica_in_process_keeps_inline_tls_and_zero_conduit_pki" {
  command = plan

  variables {
    conduit_relay_mode = "in_process"
    hub_replica_count  = 2
    enable_hub_pdb     = true
  }

  assert {
    condition = (
      module.conduit_pki.hub_tls_secret_name == null &&
      module.conduit_pki.relay_tls_secret_name == null &&
      module.conduit_pki.peer_secret_name == null &&
      length(module.relay_gke) == 0 &&
      output.chart_values.replicaCount == 2 &&
      output.chart_values.conduit.internalTls.existingSecret == "tfha-gke-h3-conduit-tls" &&
      output.chart_values.conduit.internalTls.serverName == "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc" &&
      !contains(keys(output.chart_values), "relay")
    )
    error_message = "multi-replica in_process hub must create zero conduit-pki resources and keep the inline <hub>-conduit-tls path unchanged."
  }
}

run "external_relay_ha_plans_clean_with_least_privilege_identity" {
  command = plan

  variables {
    hub_replica_count    = 2
    conduit_relay_mode   = "external"
    relay_replica_count  = 2
    enable_hub_pdb       = true
    enable_relay_pdb     = true
    enable_relay_db_user = true
  }

  assert {
    condition = (
      var.relay_db_auth == "iam" &&
      module.hub_identity.relay_workload_identity_member == "serviceAccount:tfha-test-project.svc.id.goog[tfha-gke-h3-system/scion-relay]" &&
      length(module.hub_identity.relay_iam_grants) == 4 &&
      nonsensitive(module.cloudsql_database.relay_db_password) == null &&
      module.cloudsql_database.relay_password_secret_id == null &&
      module.cloudsql_database.relay_dsn_secret_id == null &&
      output.chart_values.replicaCount == 2 &&
      output.chart_values.hub.pdb.enabled == true &&
      output.chart_values.conduit.relayMode == "external" &&
      output.chart_values.conduit.peerAuth == "hmac" &&
      output.chart_values.conduit.internalTls.existingSecret == "tfha-gke-h3-conduit-tls-hub" &&
      output.chart_values.relay.enabled == false &&
      length(module.relay_gke) == 1 &&
      output.relay_release_name == "tfha-gke-h3-scion-relay" &&
      output.relay_chart_values.replicaCount == 2 &&
      output.relay_chart_values.pdb.enabled == true &&
      output.relay_chart_values.database.auth == "iam" &&
      output.relay_chart_values.internalTls.existingSecret == "tfha-gke-h3-conduit-tls-relay"
    )
    error_message = "external relay HA plan must wire conduit-pki (2 distinct leaves), hub-gke (relay.enabled=false), IAM cloudsql-database (no password/secrets), and relay-gke (<hub>-scion-relay with database.auth=iam)."
  }

  # Four names agree: conduit-pki Hub & Relay leaf SANs, Hub internalTls.serverName,
  # Relay internalTls.serverName, and Relay hubInternalUrl host all match conduit_server_name.
  assert {
    condition = (
      output.conduit_server_name == "tfha-gke-h3-scion-hub-relay.tfha-gke-h3-system.svc" &&
      contains(module.conduit_pki.hub_leaf_dns_names, output.conduit_server_name) &&
      contains(module.conduit_pki.relay_leaf_dns_names, output.conduit_server_name) &&
      output.chart_values.conduit.internalTls.serverName == output.conduit_server_name &&
      output.relay_chart_values.internalTls.serverName == output.conduit_server_name &&
      output.relay_chart_values.hubInternalUrl == "https://${output.conduit_server_name}:9443"
    )
    error_message = "conduit-pki leaf SANs, Hub serverName, Relay serverName, and Relay hubInternalUrl must all agree on conduit_server_name."
  }

  # Hub-before-relay ordering via boot_prerequisites.hub_release_revision and relay_db_user.
  assert {
    condition = (
      contains(module.relay_gke[0].boot_prerequisites_keys, "hub_release_revision") &&
      contains(module.relay_gke[0].boot_prerequisites_keys, "relay_db_user")
    )
    error_message = "relay-gke boot_prerequisites must carry hub_release_revision and relay_db_user for strict hub-before-relay ordering."
  }
}

# Against the MOCK providers only (Terraform 1.9 has no override_during = plan,
# so computed GSA emails and the derived CLOUD_IAM_SERVICE_ACCOUNT DB role name
# resolve only at apply time; targeted to exclude google_compute_global_address,
# whose prevent_destroy blocks test teardown).
run "external_relay_ha_outputs_pass_through" {
  command = apply

  plan_options {
    target = [
      kubernetes_namespace_v1.system,
      module.conduit_pki,
      module.hub_identity,
      module.cloudsql_database,
      module.agent_runtime_k8s,
      module.hub_gke,
      module.relay_gke,
      module.hub_lb.google_compute_backend_service.this,
    ]
  }

  variables {
    hub_replica_count    = 2
    conduit_relay_mode   = "external"
    relay_replica_count  = 2
    enable_hub_pdb       = true
    enable_relay_pdb     = true
    enable_relay_db_user = true
  }

  override_resource {
    target = module.hub_identity.google_service_account.relay
    values = {
      name  = "projects/tfha-test-project/serviceAccounts/tfha-gke-h3-relay@tfha-test-project.iam.gserviceaccount.com"
      email = "tfha-gke-h3-relay@tfha-test-project.iam.gserviceaccount.com"
    }
  }

  assert {
    condition = (
      output.relay_sa_email == "tfha-gke-h3-relay@tfha-test-project.iam.gserviceaccount.com" &&
      module.cloudsql_database.relay_db_user == "tfha-gke-h3-relay@tfha-test-project.iam" &&
      nonsensitive(module.cloudsql_database.relay_db_password) == null &&
      output.chart_values.database.relayRole == "tfha-gke-h3-relay@tfha-test-project.iam" &&
      output.relay_chart_values.database.auth == "iam" &&
      output.relay_chart_values.database.user == "tfha-gke-h3-relay@tfha-test-project.iam" &&
      output.chart_values.runtime.gcpServiceAccount == "tfha-gke-h3-agent@tfha-test-project.iam.gserviceaccount.com" &&
      output.relay_chart_values.serviceAccount.gcpServiceAccount == "tfha-gke-h3-relay@tfha-test-project.iam.gserviceaccount.com" &&
      output.relay_chart_values.serviceAccount.name == "scion-relay"
    )
    error_message = "external relay HA IAM apply must wire <hub>-relay@<project>.iam to cloudsql-database, Hub database.relayRole, and Relay database.user with database.auth=iam and zero password/secrets."
  }
}

run "external_relay_ha_legacy_password_auth_fallback" {
  command = plan

  variables {
    hub_replica_count    = 2
    conduit_relay_mode   = "external"
    relay_replica_count  = 2
    enable_hub_pdb       = true
    enable_relay_pdb     = true
    enable_relay_db_user = true
    relay_db_auth        = "password"
  }

  assert {
    condition = (
      module.cloudsql_database.relay_db_user == "tfha-gke-h3-relay" &&
      module.cloudsql_database.relay_password_secret_id == "tfha-gke-h3-relay-db-password" &&
      module.cloudsql_database.relay_dsn_secret_id == "tfha-gke-h3-relay-db-dsn" &&
      output.chart_values.database.relayRole == "tfha-gke-h3-relay" &&
      output.relay_chart_values.database.auth == "password" &&
      output.relay_chart_values.database.user == "tfha-gke-h3-relay"
    )
    error_message = "relay_db_auth = \"password\" must preserve the legacy BUILT_IN <hub>-relay user, secrets, Hub database.relayRole, and Relay password auth."
  }
}

run "external_relay_without_dedicated_db_user_reuses_hub_password_auth" {
  command = plan

  variables {
    hub_replica_count    = 2
    conduit_relay_mode   = "external"
    relay_replica_count  = 2
    enable_relay_db_user = false
  }

  assert {
    condition = (
      module.cloudsql_database.relay_db_user == null &&
      !contains(keys(output.chart_values.database), "relayRole") &&
      output.relay_chart_values.database.auth == "password" &&
      output.relay_chart_values.database.user == "tfha-gke-h3"
    )
    error_message = "external relay with enable_relay_db_user = false must reuse the Hub's BUILT_IN user with database.auth = \"password\" and omit database.relayRole."
  }
}

run "invalid_relay_db_auth_is_rejected" {
  command = plan

  variables {
    relay_db_auth = "oidc"
  }

  expect_failures = [var.relay_db_auth]
}

run "relay_db_user_without_external_mode_is_rejected" {
  command = plan

  variables {
    conduit_relay_mode   = "in_process"
    enable_relay_db_user = true
  }

  expect_failures = [var.enable_relay_db_user]
}

run "hub_pdb_with_single_replica_is_rejected" {
  command = plan

  variables {
    hub_replica_count = 1
    enable_hub_pdb    = true
  }

  expect_failures = [var.enable_hub_pdb]
}

run "relay_pdb_without_external_mode_is_rejected" {
  command = plan

  variables {
    conduit_relay_mode = "in_process"
    enable_relay_pdb   = true
  }

  expect_failures = [var.enable_relay_pdb]
}

run "per_hub_firewall_opt_in" {
  command = plan

  variables {
    create_health_check_firewall = true
  }

  assert {
    condition     = module.hub_lb.firewall_destination_ranges == toset(["10.64.0.0/14"])
    error_message = "create_health_check_firewall = true must wire the cluster's pod range to the per-hub firewall rule."
  }

  assert {
    condition     = length(data.http.shared_health_check) == 0
    error_message = "create_health_check_firewall = true must skip the shared-infra firewall lookup."
  }
}

run "shared_health_check_missing_fails_plan" {
  command = plan

  # Body would otherwise pass the enabled + tcp/8080 checks, proving that
  # status_code == 200 is specifically what fails this run.
  override_data {
    target = data.http.shared_health_check[0]
    values = {
      status_code   = 404
      response_body = "{\"name\":\"tfha-allow-lb-hc\",\"disabled\":false,\"allowed\":[{\"IPProtocol\":\"tcp\",\"ports\":[\"8080\"]}]}"
    }
  }

  expect_failures = [data.http.shared_health_check[0]]
}

run "shared_health_check_disabled_fails_plan" {
  command = plan

  override_data {
    target = data.http.shared_health_check[0]
    values = {
      status_code   = 200
      response_body = "{\"name\":\"tfha-allow-lb-hc\",\"disabled\":true,\"allowed\":[{\"IPProtocol\":\"tcp\",\"ports\":[\"8080\"]}]}"
    }
  }

  expect_failures = [data.http.shared_health_check[0]]
}

run "shared_health_check_wrong_port_fails_plan" {
  command = plan

  override_data {
    target = data.http.shared_health_check[0]
    values = {
      status_code   = 200
      response_body = "{\"name\":\"tfha-allow-lb-hc\",\"disabled\":false,\"allowed\":[{\"IPProtocol\":\"tcp\",\"ports\":[\"9090\"]}]}"
    }
  }

  expect_failures = [data.http.shared_health_check[0]]
}

run "shared_health_check_tcp_all_ports_passes_plan" {
  command = plan

  override_data {
    target = data.http.shared_health_check[0]
    values = {
      status_code   = 200
      response_body = "{\"name\":\"tfha-allow-lb-hc\",\"disabled\":false,\"allowed\":[{\"IPProtocol\":\"tcp\"}]}"
    }
  }

  assert {
    condition     = length(data.http.shared_health_check) == 1
    error_message = "An allowed TCP block with omitted ports allows all TCP ports and must pass the plan-time guard."
  }
}

run "shared_health_check_protocol_all_passes_plan" {
  command = plan

  override_data {
    target = data.http.shared_health_check[0]
    values = {
      status_code   = 200
      response_body = "{\"name\":\"tfha-allow-lb-hc\",\"disabled\":false,\"allowed\":[{\"IPProtocol\":\"all\"}]}"
    }
  }

  assert {
    condition     = length(data.http.shared_health_check) == 1
    error_message = "An allowed block with IPProtocol \"all\" covers tcp/8080 and must pass the plan-time guard."
  }
}

run "shared_health_check_covering_port_range_passes_plan" {
  command = plan

  override_data {
    target = data.http.shared_health_check[0]
    values = {
      status_code   = 200
      response_body = "{\"name\":\"tfha-allow-lb-hc\",\"disabled\":false,\"allowed\":[{\"IPProtocol\":\"tcp\",\"ports\":[\"8000-9000\"]}]}"
    }
  }

  assert {
    condition     = length(data.http.shared_health_check) == 1
    error_message = "An allowed TCP port range covering hub_port (8000-9000 covers 8080) must pass the plan-time guard."
  }
}

run "shared_health_check_non_covering_port_range_fails_plan" {
  command = plan

  override_data {
    target = data.http.shared_health_check[0]
    values = {
      status_code   = 200
      response_body = "{\"name\":\"tfha-allow-lb-hc\",\"disabled\":false,\"allowed\":[{\"IPProtocol\":\"tcp\",\"ports\":[\"8000-8079\",\"8081-9000\"]}]}"
    }
  }

  expect_failures = [data.http.shared_health_check[0]]
}

run "shared_health_check_non_tcp_protocol_fails_plan" {
  command = plan

  override_data {
    target = data.http.shared_health_check[0]
    values = {
      status_code   = 200
      response_body = "{\"name\":\"tfha-allow-lb-hc\",\"disabled\":false,\"allowed\":[{\"IPProtocol\":\"udp\",\"ports\":[\"8080\"]}]}"
    }
  }

  expect_failures = [data.http.shared_health_check[0]]
}

run "public_ingress_hostname_passes_through" {
  command = plan

  variables {
    public_ingress_hostname = "public.example.com"
  }

  assert {
    condition = (
      output.public_ingress_url == "https://public.example.com" &&
      output.public_ingress_dns_record.name == "public.example.com" &&
      output.public_ingress_dns_record.type == "A" &&
      output.chart_values.hub.publicIngress.url == "https://public.example.com"
    )
    error_message = "public_ingress_hostname must wire through hub_lb and hub_gke to outputs and chart_values.hub.publicIngress.url."
  }
}
