# availability_type REGIONAL by default is not reachable from
# configurations/hub's tests (fresh_hub_plan.tftest.hcl) — the hub root
# never touches cloudsql-instance directly, and shared-lookup's shared.sql
# contract exposes only instance_name/connection_name, not
# availability_type. That coverage lives here instead, against
# configurations/shared-infra directly.
#
# mock_provider replaces google and google-beta (the only two providers this
# root and its module tree use — see versions.tf) with a schema-driven fake,
# so this runs fully offline: no GCP project, no credentials, no registry
# access.

mock_provider "google" {}
mock_provider "google-beta" {}

variables {
  project_id = "tfha-test-project"
  region     = "us-central1"
  zone       = "us-central1-a"
}

# The mock provider leaves Autopilot's purely Computed repeated blocks
# (master_auth, ip_allocation_policy) empty during plan, so we override
# module.gke_autopilot's outputs here to supply a realistic pod_cidr for
# gke_hub_health_check's fail-closed precondition.
override_module {
  target = module.gke_autopilot
  outputs = {
    name           = "tfha-agents"
    location       = "us-central1"
    endpoint       = "203.0.113.1"
    ca_certificate = "bW9jay1jYS1jZXJ0"
    pod_cidr       = "10.64.0.0/14"
  }
}

run "fresh_shared_infra_plans_clean" {
  command = plan

  # The default itself: nothing in this run's variables block overrides
  # sql_availability_type, so this is the value a fresh apply would actually
  # use.
  assert {
    condition     = var.sql_availability_type == "REGIONAL"
    error_message = "sql_availability_type must default to REGIONAL for HA."
  }

  # The value actually reaches the Cloud SQL instance resource, not just the
  # root variable — sql_availability_type output surfaces
  # module.cloudsql_instance.availability_type, which reads
  # google_sql_database_instance.this.settings[0].availability_type
  # directly.
  assert {
    condition     = output.sql_availability_type == "REGIONAL"
    error_message = "the Cloud SQL instance's settings.availability_type must be REGIONAL by default — if this disagrees with var.sql_availability_type's default, the value stopped flowing through module.cloudsql_instance."
  }

  # IAM DB authentication is enabled by default on the shared PostgreSQL instance.
  assert {
    condition = (
      var.sql_enable_iam_authentication == true &&
      module.cloudsql_instance.database_flags["cloudsql.iam_authentication"] == "on"
    )
    error_message = "shared-infra must enable cloudsql.iam_authentication = on on the shared Cloud SQL instance by default."
  }

  # Opt-in: no audit config by default.
  assert {
    condition     = length(google_project_iam_audit_config.iamcredentials) == 0
    error_message = "iamcredentials_data_access_logs defaults to false and must create no audit config."
  }

  # Shared GKE hub health-check firewall rule is created by default on TCP 8080.
  assert {
    condition = (
      google_compute_firewall.gke_hub_health_check.name == "tfha-allow-lb-hc" &&
      google_compute_firewall.gke_hub_health_check.direction == "INGRESS" &&
      toset(google_compute_firewall.gke_hub_health_check.source_ranges) == toset(["35.191.0.0/16", "130.211.0.0/22"]) &&
      google_compute_firewall.gke_hub_health_check.destination_ranges == toset(["10.64.0.0/14"]) &&
      output.gke_hub_health_check_firewall_name == "tfha-allow-lb-hc"
    )
    error_message = "shared-infra must create the <prefix>-allow-lb-hc ingress firewall rule for Google health-check/GFE ranges scoped to the pod CIDR."
  }

  assert {
    condition = (
      length(google_compute_firewall.gke_hub_health_check.allow) == 1 &&
      one(google_compute_firewall.gke_hub_health_check.allow).protocol == "tcp" &&
      tolist(one(google_compute_firewall.gke_hub_health_check.allow).ports) == tolist(["8080"])
    )
    error_message = "gke_hub_health_check_ports must default to TCP 8080."
  }
}

# Proves the cluster's pod CIDR flows from module.gke_autopilot into the
# shared firewall's destination_ranges (override_module supplies a realistic
# pod_cidr since mock_provider leaves Autopilot's computed ip_allocation_policy
# block empty) and that multiple custom ports are deduplicated and sorted.
run "gke_hub_health_check_firewall_pod_cidr_and_custom_ports" {
  command = plan

  variables {
    gke_hub_health_check_ports = [9090, 8080, 9090]
  }

  override_module {
    target = module.gke_autopilot
    outputs = {
      name           = "tfha-agents"
      location       = "us-central1"
      endpoint       = "203.0.113.1"
      ca_certificate = "bW9jay1jYS1jZXJ0"
      pod_cidr       = "10.64.0.0/14"
    }
  }

  assert {
    condition     = google_compute_firewall.gke_hub_health_check.destination_ranges == toset(["10.64.0.0/14"])
    error_message = "shared health-check firewall destination_ranges must be the cluster's pod CIDR."
  }

  assert {
    condition = (
      length(google_compute_firewall.gke_hub_health_check.allow) == 1 &&
      one(google_compute_firewall.gke_hub_health_check.allow).protocol == "tcp" &&
      tolist(one(google_compute_firewall.gke_hub_health_check.allow).ports) == tolist(["8080", "9090"])
    )
    error_message = "gke_hub_health_check_ports must allow all distinct configured TCP ports in deterministic order."
  }
}

run "empty_gke_hub_health_check_ports_rejected" {
  command = plan

  variables {
    gke_hub_health_check_ports = []
  }

  expect_failures = [var.gke_hub_health_check_ports]
}

run "out_of_range_gke_hub_health_check_port_rejected" {
  command = plan

  variables {
    gke_hub_health_check_ports = [8080, 70000]
  }

  expect_failures = [var.gke_hub_health_check_ports]
}

run "null_element_in_gke_hub_health_check_ports_rejected" {
  command = plan

  variables {
    gke_hub_health_check_ports = [8080, null]
  }

  expect_failures = [var.gke_hub_health_check_ports]
}

run "null_pod_cidr_fails_closed" {
  command = plan

  override_module {
    target = module.gke_autopilot
    outputs = {
      name           = "tfha-agents"
      location       = "us-central1"
      endpoint       = "203.0.113.1"
      ca_certificate = "bW9jay1jYS1jZXJ0"
      pod_cidr       = null
    }
  }

  expect_failures = [google_compute_firewall.gke_hub_health_check]
}

run "zero_pod_cidr_fails_closed" {
  command = plan

  override_module {
    target = module.gke_autopilot
    outputs = {
      name           = "tfha-agents"
      location       = "us-central1"
      endpoint       = "203.0.113.1"
      ca_certificate = "bW9jay1jYS1jZXJ0"
      pod_cidr       = "0.0.0.0/0"
    }
  }

  expect_failures = [google_compute_firewall.gke_hub_health_check]
}

run "iamcredentials_data_access_logs_opt_in" {
  command = plan

  variables {
    iamcredentials_data_access_logs = true
  }

  assert {
    condition     = length(google_project_iam_audit_config.iamcredentials) == 1
    error_message = "the opt-in must create exactly one audit config."
  }

  assert {
    condition = (
      google_project_iam_audit_config.iamcredentials[0].service == "iamcredentials.googleapis.com" &&
      google_project_iam_audit_config.iamcredentials[0].project == "tfha-test-project" &&
      [for c in google_project_iam_audit_config.iamcredentials[0].audit_log_config : c.log_type] == ["DATA_READ"]
    )
    error_message = "the audit config must enable DATA_READ for iamcredentials.googleapis.com on the project."
  }
}
