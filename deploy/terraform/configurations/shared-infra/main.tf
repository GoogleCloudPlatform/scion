provider "google" {
  project = var.project_id
  region  = var.region
}

provider "google-beta" {
  project = var.project_id
  region  = var.region
}

module "project_services" {
  source = "../../modules/project-services"

  project_id = var.project_id
}

module "network" {
  source = "../../modules/network"

  project_id        = var.project_id
  region            = var.region
  name_prefix       = var.name_prefix
  subnet_cidr       = var.subnet_cidr
  psa_prefix_length = var.psa_prefix_length

  depends_on = [module.project_services]
}

module "cloudsql_instance" {
  source = "../../modules/cloudsql-instance"

  project_id                = var.project_id
  region                    = var.region
  name_prefix               = var.name_prefix
  network_id                = module.network.network_id
  psa_connection            = module.network.psa_connection
  tier                      = var.sql_tier
  availability_type         = var.sql_availability_type
  max_connections           = var.sql_max_connections
  enable_iam_authentication = var.sql_enable_iam_authentication
  deletion_protection       = var.deletion_protection
}

module "filestore" {
  source = "../../modules/filestore"

  project_id          = var.project_id
  zone                = var.zone
  name_prefix         = var.name_prefix
  network_name        = module.network.network_name
  tier                = var.filestore_tier
  capacity_gb         = var.filestore_capacity_gb
  share_name          = var.filestore_share_name
  deletion_protection = var.deletion_protection

  depends_on = [module.network]
}

module "gke_autopilot" {
  source = "../../modules/gke-autopilot"

  project_id                 = var.project_id
  region                     = var.region
  name_prefix                = var.name_prefix
  network_id                 = module.network.network_id
  subnet_id                  = module.network.subnet_id
  release_channel            = var.gke_release_channel
  master_authorized_networks = var.gke_master_authorized_networks
  deletion_protection        = var.deletion_protection

  # The cluster is created after the services that attach to the VPC: an
  # Autopilot cluster created while those attachments were still being added
  # has come up without ever provisioning nodes. Do not remove this to
  # parallelise the apply.
  create_after = [
    module.network.psa_connection,
    module.filestore.instance,
    module.cloudsql_instance.instance,
  ]
}

# --- Shared GKE hub health-check firewall ---
#
# Health checks and the global external ALB's proxies reach GKE hub NEG
# endpoints (pod IP:port) from Google's documented ranges. Autopilot nodes
# carry no tags Terraform controls, so the rule is scoped by port, source
# range and destination range (the cluster's pod CIDR) rather than by target
# tag. Because that scope already covers every pod in the shared cluster,
# shared-infra owns this single rule for all GKE hubs instead of each hub-gke
# root creating an identical duplicate.
locals {
  # Google's documented source ranges for health checks and for the global
  # external ALB's proxies reaching NEG endpoints.
  gke_hub_health_check_source_ranges = ["35.191.0.0/16", "130.211.0.0/22"]
}

resource "google_compute_firewall" "gke_hub_health_check" {
  project   = var.project_id
  name      = "${var.name_prefix}-allow-lb-hc"
  network   = module.network.network_name
  direction = "INGRESS"

  source_ranges = local.gke_hub_health_check_source_ranges
  # Valid on INGRESS: https://docs.cloud.google.com/firewall/docs/firewalls ("Destinations for ingress rules").
  destination_ranges = [module.gke_autopilot.pod_cidr]

  allow {
    protocol = "tcp"
    ports    = sort([for p in distinct(var.gke_hub_health_check_ports) : tostring(p)])
  }

  # Fail closed if the cluster pod CIDR is null, empty, or 0.0.0.0/N: an
  # INGRESS rule with empty destination_ranges matches every VM and alias IP
  # in the VPC. Deferred to apply on a fresh cluster (when pod_cidr is unknown).
  lifecycle {
    precondition {
      condition = module.gke_autopilot.pod_cidr == null ? false : (
        can(cidrhost(module.gke_autopilot.pod_cidr, 0)) &&
        !startswith(module.gke_autopilot.pod_cidr, "0.0.0.0/")
      )
      error_message = "gke_hub_health_check: cluster pod CIDR must be a non-empty IPv4 CIDR (not 0.0.0.0/N); refusing to create an ingress firewall rule without a pod-range destination."
    }
  }
}

module "artifact_registry" {
  source = "../../modules/artifact-registry"

  project_id  = var.project_id
  region      = var.region
  name_prefix = var.name_prefix

  depends_on = [module.project_services]
}

# --- iamcredentials data-access audit logs (opt-in) ---
#
# Logs every token minted through iamcredentials.googleapis.com
# (GenerateIdToken, GenerateAccessToken, SignJwt, ...). modules/hub-test-runner
# refuses to grant token creation without it. Audit configs are project-level,
# so this root owns it once rather than each hub.
#
# google_project_iam_audit_config is authoritative for this one service: it
# replaces any audit config for iamcredentials.googleapis.com set outside
# Terraform (including exempted members). Other services' audit configs and
# all IAM bindings are untouched.
resource "google_project_iam_audit_config" "iamcredentials" {
  count = var.iamcredentials_data_access_logs ? 1 : 0

  project = var.project_id
  service = "iamcredentials.googleapis.com"

  audit_log_config {
    log_type = "DATA_READ"
  }
}

# --- Destroy guardrail ---
#
# GCP does not refuse to delete a Cloud SQL instance that still has hub
# databases on it (nor a Filestore instance with active clients, nor a GKE
# cluster with namespaces) — so the guardrail has to live here, not rely on
# the API to say no. To tear this stack down you must first apply with
# deletion_protection=false, and that apply fails while any hub database
# still exists on the shared instance. The protection-off state is therefore
# unreachable while hubs are present, which makes the subsequent `destroy`
# safe. A hub's database is the proxy for the whole hub: every hub root
# creates exactly one (cloudsql-database), and never manages the instance
# itself (reviewer check: google_sql_database_instance appears only in
# modules/cloudsql-instance).
#
# Required shape (reproduced offline on TF 1.9.8, and confirmed live against
# a real project — including a false alarm on this exact block from a stale
# checkout, retracted once re-run against the actual commit: 23-resource
# plan, exit 0, no 403): evaluated at PLAN, with NO module dependency,
# tolerant of the instance not existing yet. `instance =
# module.cloudsql_instance.instance_name` looks more correct (a resource
# reference instead of a literal), but it is exactly the bug: it defers this
# read to APPLY time, ordered *after* the instance update. On `apply -var
# deletion_protection=false` with hubs still present,
# `settings.deletion_protection_enabled` would flip off *before*
# the precondition below fails — precisely the state transition this guard
# exists to prevent. The literal name plus an existence check first is not a
# style choice; do not "fix" it back to a module reference.
#
# An intent-based alternative (`count = var.deletion_protection ? 0 : 1`,
# skipping the existence probe) was considered and rejected: this
# existence-based shape keys the guard on whether the instance is actually
# there, so it stays live and accurate during normal operation rather than
# only when someone is already trying to turn protection off.
data "google_sql_database_instances" "all" {
  project = var.project_id
}

locals {
  shared_pg_name   = "${var.name_prefix}-pg"
  shared_pg_exists = contains([for i in data.google_sql_database_instances.all.instances : i.name], local.shared_pg_name)
}

data "google_sql_databases" "on_instance" {
  count    = local.shared_pg_exists ? 1 : 0
  project  = var.project_id
  instance = local.shared_pg_name
}

locals {
  hub_dbs = local.shared_pg_exists ? [
    for d in data.google_sql_databases.on_instance[0].databases : d.name if d.name != "postgres"
  ] : []
}

# No depends_on, deliberately: it would create exactly the apply-time
# ordering this shape avoids.
resource "terraform_data" "destroy_guard" {
  input = var.deletion_protection

  lifecycle {
    precondition {
      condition     = var.deletion_protection || length(local.hub_dbs) == 0
      error_message = "destroy_guard: hubs still exist on this shared infra (databases: ${join(", ", local.hub_dbs)}). Destroy every hub root first."
    }
  }
}
