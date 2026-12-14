provider "google" {
  project = var.project_id
  region  = var.region
}

# The shared GKE cluster pre-exists (configurations/shared-infra); nothing in
# this root creates or replaces it, so configuring providers from it is safe.
data "google_client_config" "me" {}

provider "kubernetes" {
  host                   = "https://${module.shared_lookup.shared.gke.endpoint}"
  cluster_ca_certificate = base64decode(module.shared_lookup.shared.gke.ca_certificate)
  token                  = data.google_client_config.me.access_token

  # Autopilot's warden stamps autopilot.gke.io/* annotations (see
  # configurations/hub). The GKE NEG controller writes
  # cloud.google.com/neg-status back onto hub-gke's NEG Service; without
  # ignoring it every plan after the first would try to remove it.
  ignore_annotations = [
    "^autopilot\\.gke\\.io/.*",
    "^cloud\\.google\\.com/neg-status$",
  ]
}

provider "helm" {
  kubernetes = {
    host                   = "https://${module.shared_lookup.shared.gke.endpoint}"
    cluster_ca_certificate = base64decode(module.shared_lookup.shared.gke.ca_certificate)
    token                  = data.google_client_config.me.access_token
  }
}

module "shared_lookup" {
  source = "../../modules/shared-lookup"

  project_id    = var.project_id
  region        = var.region
  zone          = var.zone
  shared_prefix = var.shared_prefix
  share_name    = var.shared_share_name
}

# The cluster's zones (the default NEG zone list), its control-plane version,
# and (only when create_health_check_firewall is opted into) its pod range,
# read from the cluster itself rather than restated.
#
# By default the GKE NEG controller creates a standalone NEG only in zones
# that have nodes, while node_locations lists every zone, so a small cluster
# would fail hub-lb's per-zone NEG reads on every apply. hub-gke therefore
# lists the zones in the NEG annotation ("zones"), which makes the controller
# pre-provision a NEG in each of them, with or without nodes. That field
# needs GKE 1.36.2-gke.3104000 or later; older control planes ignore it.
# https://docs.cloud.google.com/kubernetes-engine/docs/how-to/standalone-neg
# ("Pre-provisioning empty NEGs").
#
# A postcondition, not a precondition: master_version is an attribute of
# this data source, known only once it has been read. The version is
# compared field by field as numbers (major, minor, patch, gke build),
# never as strings.
data "google_container_cluster" "agents" {
  project  = var.project_id
  location = module.shared_lookup.shared.gke.location
  name     = module.shared_lookup.shared.gke.name

  lifecycle {
    postcondition {
      # try(): an unparseable version fails the check instead of erroring.
      condition = try(alltrue([
        for v in [[for x in regex("^(\\d+)\\.(\\d+)\\.(\\d+)-gke\\.(\\d+)", self.master_version) : tonumber(x)]] : (
          v[0] != local.neg_zones_min_gke_version[0] ? v[0] > local.neg_zones_min_gke_version[0] :
          v[1] != local.neg_zones_min_gke_version[1] ? v[1] > local.neg_zones_min_gke_version[1] :
          v[2] != local.neg_zones_min_gke_version[2] ? v[2] > local.neg_zones_min_gke_version[2] :
          v[3] >= local.neg_zones_min_gke_version[3]
        )
      ]), false)
      error_message = "cluster ${self.name} runs GKE ${self.master_version}, but the NEG annotation's \"zones\" field (which makes the NEG controller create a NEG in every zone hub-lb reads, with or without nodes) needs ${join(".", slice(local.neg_zones_min_gke_version, 0, 3))}-gke.${local.neg_zones_min_gke_version[3]} or later. Upgrade the control plane first; see this configuration's README, \"NEG zones\"."
    }
  }
}

locals {
  # One source for the hub's identity: hub-identity's secret-prefix naming
  # and the chart's hub.hubId must never diverge (see configurations/hub).
  hub_id = var.hub_name

  image_registry = coalesce(var.image_registry, module.shared_lookup.shared.artifact_registry.repo_url)

  # The hub pod's KSA. hub-identity's Workload Identity grant and the
  # chart's serviceAccount.name both come from this one value.
  hub_ksa = {
    namespace = "${var.hub_name}-system"
    name      = "scion-hub"
  }

  relay_ksa = {
    namespace = "${var.hub_name}-system"
    name      = "scion-relay"
  }

  external_relay = var.conduit_relay_mode == "external"

  # Effective DB auth mode for separate relay pods: uses var.relay_db_auth
  # (default "iam") when a dedicated relay DB user is enabled, or "password"
  # when reusing the Hub's BUILT_IN <hub_name> user.
  relay_effective_db_auth = var.enable_relay_db_user ? var.relay_db_auth : "password"

  # Single source of truth for the internal Conduit hop TLS server_name, matching
  # scion-hub's _helpers.tpl (<fullname>-relay.<namespace>.svc). Passed identically
  # to conduit-pki (leaf SANs), hub-gke (conduit.internalTls.serverName), and
  # relay-gke (hubInternalUrl and internalTls.serverName).
  hub_chart_fullname = (
    strcontains(local.hub_id, "scion-hub") && !endswith(local.hub_id, "-scion-hub")
    ? local.hub_id
    : "${local.hub_id}-scion-hub"
  )
  conduit_server_name = "${local.hub_chart_fullname}-relay.${local.hub_ksa.namespace}.svc"

  # Every zone the cluster's nodes may run in. There is deliberately no
  # override: a subset would leave pods in unattached zones (README, "NEG zones").
  neg_zones = sort(tolist(data.google_container_cluster.agents.node_locations))

  # 1.36.2-gke.3104000 as [major, minor, patch, gke build]: the first GKE
  # version whose NEG controller honours the annotation's "zones" field.
  neg_zones_min_gke_version = [1, 36, 2, 3104000]

  # The hub pod's container port: the NEG endpoints, the health check and the
  # chart's hub.webPort all use it. configurations/shared-infra's
  # gke_hub_health_check_ports (default [8080]) must include this port.
  hub_port = 8080
}

module "hub_identity" {
  source = "../../modules/hub-identity"

  project_id     = var.project_id
  project_number = module.shared_lookup.shared.project_number
  hub_name       = local.hub_id

  hub_workload_identity_ksa   = local.hub_ksa
  enable_relay_identity       = local.external_relay
  relay_workload_identity_ksa = local.external_relay ? local.relay_ksa : null
}

module "cloudsql_database" {
  source = "../../modules/cloudsql-database"

  project_id          = var.project_id
  instance_name       = module.shared_lookup.shared.sql.instance_name
  hub_name            = var.hub_name
  hub_sa_email        = module.hub_identity.hub_sa_email
  sql_connection_name = module.shared_lookup.shared.sql.connection_name
  password_rotation   = var.db_password_rotation
  enable_relay_user   = var.enable_relay_db_user
  relay_user_type     = var.relay_db_auth == "iam" ? "CLOUD_IAM_SERVICE_ACCOUNT" : "BUILT_IN"
  relay_sa_email      = var.enable_relay_db_user && var.relay_db_auth == "iam" ? module.hub_identity.relay_sa_email : null
}

module "agent_runtime_k8s" {
  source = "../../modules/agent-runtime-k8s"

  hub_name         = var.hub_name
  project_id       = var.project_id
  hub_sa_email     = module.hub_identity.hub_sa_email
  hub_sa_unique_id = module.hub_identity.hub_sa_unique_id
  agent_sa_email   = module.hub_identity.agent_sa_email

  # The chart grants its own KSA in this namespace (rbac.create with
  # runtime.namespace); the hub pod never presents the GSA identities this
  # module's Role would bind.
  create_hub_rbac = false

  nfs = {
    server     = module.shared_lookup.shared.nfs.server
    share_path = module.shared_lookup.shared.nfs.share_path
  }

  nfs_uid      = var.nfs_uid
  nfs_gid      = var.nfs_gid
  subpath_root = var.nfs_subpath_root
  capacity     = var.nfs_capacity
}

module "hub_lb" {
  source = "../../modules/hub-lb"

  project_id                   = var.project_id
  project_number               = module.shared_lookup.shared.project_number
  name                         = var.hub_name
  hostname                     = var.hostname
  public_ingress_hostname      = var.public_ingress_hostname
  port                         = local.hub_port
  create_health_check_firewall = var.create_health_check_firewall

  # Passed only when opting into the legacy per-hub firewall rule; by default
  # configurations/shared-infra owns one shared rule for the cluster's pod CIDR.
  network  = var.create_health_check_firewall ? module.shared_lookup.shared.network.name : null
  pod_cidr = var.create_health_check_firewall ? data.google_container_cluster.agents.ip_allocation_policy[0].cluster_ipv4_cidr_block : null

  # Unknown until hub-gke's NEG Service exists, which defers the NEG reads
  # to apply on a fresh hub (see the README's NEG race note).
  neg_name  = module.hub_gke.neg_name
  neg_zones = local.neg_zones

  enable_http_redirect = var.enable_http_redirect
  iap_members          = var.iap_members
  transport_sa_email   = module.hub_identity.transport_sa_email
}

# Fail closed at plan time if shared-infra has not yet created the shared
# health-check firewall rule (or if it is disabled or omits local.hub_port).
# This prevents manual applies and the automated daily CD pipeline from
# destroying a live per-hub rule before the shared rule exists. Uses the GCE
# REST API directly because hashicorp/google v8.4 has no google_compute_firewall
# data source; requires only compute.firewalls.get, already granted by
# roles/compute.networkViewer and roles/compute.securityAdmin.
data "http" "shared_health_check" {
  count = var.create_health_check_firewall ? 0 : 1

  url = "https://compute.googleapis.com/compute/v1/projects/${var.project_id}/global/firewalls/${var.shared_prefix}-allow-lb-hc"
  request_headers = {
    Authorization = "Bearer ${data.google_client_config.me.access_token}"
    Accept        = "application/json"
  }

  lifecycle {
    postcondition {
      condition = (
        self.status_code == 200 &&
        !coalesce(try(jsondecode(self.response_body).disabled, false), false) &&
        anytrue(try([
          for a in jsondecode(self.response_body).allowed : (
            contains(["tcp", "all"], lower(try(a.IPProtocol, ""))) && (
              try(length(a.ports), 0) == 0 ? true : anytrue([
                for p in try(a.ports, []) : (
                  try(tostring(p) == tostring(local.hub_port), false) ? true : (
                    try(length(split("-", tostring(p))) == 2, false) ? try(
                      tonumber(split("-", tostring(p))[0]) <= local.hub_port &&
                      local.hub_port <= tonumber(split("-", tostring(p))[1]),
                      false,
                    ) : false
                  )
                )
              ])
            )
          )
        ], []))
      )
      error_message = "shared health-check firewall rule \"${var.shared_prefix}-allow-lb-hc\" must exist, be enabled, and allow tcp/${local.hub_port} before hub-gke can omit its per-hub rule (HTTP ${coalesce(self.status_code, 0)}). Apply configurations/shared-infra first (or temporarily set create_health_check_firewall = true); see configurations/hub-gke/README.md, \"Health-check firewall\"."
    }
  }
}

# Hoisted from modules/hub-gke so the DAG stays acyclic:
#   namespace -> conduit_pki -> hub_gke -> relay_gke
# The moved block preserves existing namespaces with zero destroy/recreate.
resource "kubernetes_namespace_v1" "system" {
  metadata {
    name = local.hub_ksa.namespace
  }
}

moved {
  from = module.hub_gke.kubernetes_namespace_v1.system
  to   = kubernetes_namespace_v1.system
}

moved {
  from = module.hub_gke.random_password.conduit_peer[0]
  to   = module.conduit_pki.random_password.peer[0]
}

moved {
  from = module.hub_gke.kubernetes_secret_v1.conduit_peer[0]
  to   = module.conduit_pki.kubernetes_secret_v1.peer[0]
}

module "conduit_pki" {
  source = "../../modules/conduit-pki"

  mode                 = "terraform"
  hub_name             = local.hub_id
  namespace            = kubernetes_namespace_v1.system.metadata[0].name
  enable_hop_tls       = local.external_relay && var.iap_oauth_client_id != null
  enable_peer_secret   = local.external_relay && var.iap_oauth_client_id != null
  server_name          = local.external_relay ? local.conduit_server_name : ""
  peer_secret_rotation = var.conduit_peer_secret_rotation
}

module "hub_gke" {
  source = "../../modules/hub-gke"

  project_id       = var.project_id
  region           = var.region
  hub_name         = local.hub_id
  create_namespace = false
  namespace        = kubernetes_namespace_v1.system.metadata[0].name

  # Front-door contract: public_url, iap_audience, and optional public_ingress_url.
  public_url         = module.hub_lb.public_url
  iap_audience       = module.hub_lb.iap_audience
  public_ingress_url = module.hub_lb.public_ingress_url

  image_repository = "${module.shared_lookup.shared.artifact_registry.repo_url}/scion-hub-gke"
  image_digest     = var.hub_image_digest

  hub_sa_email        = module.hub_identity.hub_sa_email
  transport_sa_email  = module.hub_identity.transport_sa_email
  ksa_name            = local.hub_ksa.name
  iap_oauth_client_id = var.iap_oauth_client_id
  admin_emails        = var.admin_emails

  test_identities_enabled = var.test_identities_enabled

  image_registry    = local.image_registry
  runtime_namespace = module.agent_runtime_k8s.namespace
  port              = local.hub_port
  neg_zones         = local.neg_zones

  # hub-identity grants <hub>-agent no Secret Manager roles, and the chart's
  # RBAC omits SecretProviderClass: resolved secrets go through namespaced
  # Kubernetes Secrets instead (Autopilot tolerances stay auto-detected).
  agent_runtime_gke_mode = false

  db_name              = module.cloudsql_database.db_name
  db_user              = module.cloudsql_database.db_user
  db_password          = module.cloudsql_database.db_password
  db_password_rotation = var.db_password_rotation
  sql_connection_name  = module.shared_lookup.shared.sql.connection_name

  # The same NFS share and claim agent_runtime_k8s sets up. The chart mounts
  # this export in the hub pod at <mount_root>/<hub_name> and renders
  # server.project_storage from the same values; the nfs_workspace output
  # (outputs.tf) checks they agree with agent_runtime_k8s.
  nfs = {
    server  = module.shared_lookup.shared.nfs.server
    export  = module.agent_runtime_k8s.nfs_export
    pv_name = module.agent_runtime_k8s.pv_name
  }
  nfs_subpath_root  = var.nfs_subpath_root
  nfs_homes         = var.nfs_homes
  nfs_homes_options = var.nfs_homes_options

  # The hub runs as the uid/gid agent_runtime_k8s chowns the export to, from
  # the same two variables, because the hub writes workspaces agents read.
  # When nfs_uid is the default 1000, omit hub_run_as_uid (null) so the chart
  # omits runAsUser and kubelet enforces runAsNonRoot against hub-gke's
  # USER 1000:1000 (workspaceStorage.nfs defaults uid to 1000 when null).
  hub_run_as_uid = var.nfs_uid == 1000 ? null : var.nfs_uid
  hub_run_as_gid = var.nfs_gid

  hub_replica_count            = var.hub_replica_count
  conduit_relay_mode           = var.conduit_relay_mode
  relay_replica_count          = var.relay_replica_count
  enable_hub_pdb               = var.enable_hub_pdb
  enable_relay_pdb             = var.enable_relay_pdb
  relay_sa_email               = module.hub_identity.relay_sa_email
  relay_ksa_name               = local.relay_ksa.name
  relay_db_user                = var.enable_relay_db_user ? module.cloudsql_database.relay_db_user : null
  relay_db_password            = null
  conduit_tls_secret_name      = local.external_relay ? module.conduit_pki.hub_tls_secret_name : null
  conduit_peer_secret_name     = local.external_relay ? module.conduit_pki.peer_secret_name : null
  conduit_peer_secret_checksum = local.external_relay && module.conduit_pki.peer_secret_checksum != null ? module.conduit_pki.peer_secret_checksum : ""
  conduit_server_name          = local.external_relay ? local.conduit_server_name : null
  manage_inline_relay          = false

  # Real resource attributes only (see hub-gke's variable). The hub pod
  # reaches Secret Manager, Cloud SQL and GCS as the hub GSA through
  # Workload Identity, so helm_release.hub waits for those grants to exist.
  boot_prerequisites = {
    hub_workload_identity = module.hub_identity.hub_workload_identity_member
    hub_iam_grants        = join(",", module.hub_identity.hub_iam_grants)
  }
}

module "relay_gke" {
  source = "../../modules/relay-gke"
  count  = local.external_relay && var.iap_oauth_client_id != null ? 1 : 0

  project_id       = var.project_id
  hub_name         = local.hub_id
  namespace        = kubernetes_namespace_v1.system.metadata[0].name
  image_repository = "${module.shared_lookup.shared.artifact_registry.repo_url}/scion-hub-gke"
  image_digest     = coalesce(var.relay_image_digest, var.hub_image_digest)
  hub_image_digest = var.hub_image_digest

  allow_version_skew = var.allow_relay_version_skew
  replicas           = var.relay_replica_count
  enable_pdb         = var.enable_relay_pdb

  hub_internal_url     = "https://${local.conduit_server_name}:9443"
  public_url           = module.hub_lb.public_url
  server_name          = local.conduit_server_name
  tls_secret_name      = module.conduit_pki.relay_tls_secret_name
  peer_secret_name     = module.conduit_pki.peer_secret_name
  peer_secret_key      = module.conduit_pki.peer_secret_key
  peer_secret_checksum = module.conduit_pki.peer_secret_checksum

  relay_sa_email = module.hub_identity.relay_sa_email
  relay_ksa_name = local.relay_ksa.name

  sql_connection_name  = module.shared_lookup.shared.sql.connection_name
  db_name              = module.cloudsql_database.db_name
  db_auth              = local.relay_effective_db_auth
  db_user              = var.enable_relay_db_user ? module.cloudsql_database.relay_db_user : module.cloudsql_database.db_user
  db_password          = local.relay_effective_db_auth == "iam" ? null : (var.enable_relay_db_user ? module.cloudsql_database.relay_db_password : module.cloudsql_database.db_password)
  db_password_rotation = local.relay_effective_db_auth == "iam" ? "" : var.db_password_rotation

  hub_replica_count      = var.hub_replica_count
  hub_db_max_open_conns  = try(module.hub_gke.chart_values.database.maxOpenConns, 25)
  max_connections_budget = var.max_connections_budget
  lb_backend_timeout_sec = module.hub_lb.backend_service.timeout_sec

  # Strict hub-before-relay ordering: helm_release.relay waits for
  # helm_release.hub (which runs AutoMigrate + ApplyRelayRoleGrants before
  # /readyz returns 200) plus the relay GSA's Workload Identity, IAM grants,
  # and dedicated Cloud SQL user (when enabled).
  boot_prerequisites = merge(
    {
      hub_release_revision    = tostring(module.hub_gke.hub_release_revision)
      relay_workload_identity = module.hub_identity.relay_workload_identity_member
      relay_iam_grants        = join(",", module.hub_identity.relay_iam_grants)
    },
    var.enable_relay_db_user ? {
      relay_db_user = module.cloudsql_database.relay_db_user
    } : {},
  )
}

# Optional test-runner identities, off by default. The backend service name
# is read here at the root: modules/hub-gke must not consume hub-lb
# attributes beyond the front-door contract, but this module may.
#
# Gated on enabled only. test_runner.impersonators is validated in one
# place, the module's own variable, which fails the plan on invalid input.
module "hub_test_runner" {
  source = "../../modules/hub-test-runner"
  count  = var.test_runner.enabled ? 1 : 0

  project_id                  = var.project_id
  hub_name                    = var.hub_name
  impersonators               = var.test_runner.impersonators
  backend_service_name        = module.hub_lb.backend_service.name
  alert_notification_channels = var.test_runner.alert_notification_channels
}

# Same pattern as hub-cloudrun's check of the same name. Here an unset client
# ID means more than "transport disabled": the hub itself is not installed,
# because the chart refuses transport mode iap without it. Warns, never fails.
check "transport_audience_configured" {
  assert {
    condition     = var.iap_oauth_client_id != null
    error_message = "the hub is NOT installed (helm_release skipped, output hub_installed = false) until iap_oauth_client_id is set — see this configuration's README, \"First install\", to discover the Google-managed client ID and re-apply."
  }
}
