variable "project_id" {
  description = "GCP project ID."
  type        = string
}

variable "region" {
  description = "Region for the artifacts bucket."
  type        = string
}

variable "hub_name" {
  description = "Hub name. Used verbatim as the chart's hub.hubId (which drives hub-prefixed Secret Manager naming, so it must equal hub-identity's hub_name) and as the Helm release name."
  type        = string

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{2,15}$", var.hub_name))
    error_message = "hub_name must match ^[a-z][a-z0-9-]{2,15}$."
  }
}

# --- Front-door contract ---
#
# These two are the ONLY values this module takes from the front door. Any
# front (this repo's hub-lb today, a Cloud Run IAP front later) that
# produces them can sit in front of this module. Do not add inputs that
# carry other front-door attributes.

variable "public_url" {
  description = "Front-door contract. The hub's external URL (https://...), rendered as the chart's hub.baseUrl."
  type        = string

  validation {
    condition     = can(regex("^https://[^\\s/]+$", var.public_url))
    error_message = "public_url must be https://<host> with no path or trailing slash."
  }
}

variable "iap_audience" {
  description = "Front-door contract. The IAP JWT audience the hub verifies (the chart's auth.proxy.iap.audience), e.g. /projects/<number>/global/backendServices/<id>."
  type        = string
}

variable "public_ingress_url" {
  description = "Optional front-door contract. The non-IAP public ingress URL (https://<host>), rendered as the chart's hub.publicIngress.url when non-empty. Null or empty omits hub.publicIngress so existing chart_values stay unchanged."
  type        = string
  default     = null

  validation {
    condition     = var.public_ingress_url == null || var.public_ingress_url == "" || can(regex("^https://[^\\s/?#@]+$", var.public_ingress_url))
    error_message = "public_ingress_url must be null, empty, or https://<host> with no path, query, fragment, or userinfo."
  }
}

# --- Image ---

variable "image_repository" {
  description = "Hub image repository without tag or digest, e.g. <artifact registry repo url>/scion-hub-gke (the root Dockerfile's hub-gke target)."
  type        = string

  validation {
    condition     = !can(regex("[@:]", element(split("/", var.image_repository), length(split("/", var.image_repository)) - 1)))
    error_message = "image_repository must not carry a tag or digest; pin the image with image_digest."
  }
}

variable "image_digest" {
  description = "Hub image digest (sha256:<64 hex>). Required: the hub is pinned by digest, never by a tag, and never by latest."
  type        = string

  validation {
    condition     = can(regex("^sha256:[0-9a-f]{64}$", var.image_digest))
    error_message = "image_digest must be sha256:<64 lowercase hex>."
  }
}

# --- Identity ---

variable "hub_sa_email" {
  description = "Hub GSA email (hub-identity). Bound to the chart's KSA via Workload Identity (serviceAccount.gcpServiceAccount) and granted objectAdmin on the artifacts bucket."
  type        = string
}

variable "transport_sa_email" {
  description = "Transport SA email (hub-identity), the chart's auth.transport.platformAuthSa."
  type        = string
}

variable "ksa_name" {
  description = "Name of the Kubernetes service account the chart creates for the hub pod. hub-identity's hub_workload_identity_ksa must name the same { namespace, name }; the root passes both from one local."
  type        = string
  default     = "scion-hub"
}

variable "iap_oauth_client_id" {
  description = "The IAP OAuth client ID agents present as their token audience (the chart's auth.transport.oidcAudience). Null skips the Helm release entirely: the chart refuses to render transport mode iap without it, and the hub's HA preflight accepts no other transport mode on this shape. Everything else (namespace, NEG Service, bucket) is still created. Set it and re-apply to install the hub; see the README."
  type        = string
  default     = null

  validation {
    condition     = var.iap_oauth_client_id == null || can(regex("^[0-9a-zA-Z-]+\\.apps\\.googleusercontent\\.com$", var.iap_oauth_client_id))
    error_message = "iap_oauth_client_id must be null or end in .apps.googleusercontent.com."
  }
}

variable "test_identities_enabled" {
  description = "Sets the chart's hub.hubClass = \"test\" and hub.testIdentities.enabled = true, which lets the hub issue test identities. Default false leaves both out of the chart values entirely (the chart's defaults are \"\" and false). Unrelated to test login, which the chart does not offer."
  type        = bool
  default     = false
  nullable    = false
}

variable "admin_emails" {
  description = "Emails seeded as hub admins (the chart's hub.adminEmails)."
  type        = list(string)
  default     = []
}

# --- Runtime ---

variable "image_registry" {
  description = "Registry the hub rewrites bare agent images against (the chart's agents.imageRegistry)."
  type        = string
}

variable "runtime_namespace" {
  description = "Namespace agent pods run in (agent-runtime-k8s's namespace output). The chart renders its Role/RoleBinding there for the hub's KSA. Pass the module output, not a literal, so the namespace exists before the release."
  type        = string
}

# --- Workspace storage (NFS) ---
#
# Rendered through the chart's workspaceStorage.nfs value, which writes
# settings.yaml server.project_storage and mounts the export in the hub pod.
# Single-source these with the agent-runtime-k8s module in the calling
# configuration.

variable "nfs" {
  description = "This hub's NFS share: { server, export, pv_name }. server is the Filestore server IP (shared.nfs.server); export is this hub's NFS export path, e.g. \"/scion/<hub_name>\" (agent-runtime-k8s output nfs_export); pv_name is the PersistentVolumeClaim name agent pods mount this share through (agent-runtime-k8s output pv_name); optional: empty makes agent pods mount the share inline, one NFS volume per directory with no mount options, which needs the hub pod's mount of the export to be writable by hub_run_as_uid. Rendered as the chart's workspaceStorage.nfs.server, .export and .pvName."
  type = object({
    server  = string
    export  = string
    pv_name = optional(string, "")
  })
  nullable = false

  # These mirror the chart's guards in scion-hub.nfsWorkspace
  # (deploy/helm/scion-hub/templates/_helpers.tpl), which trims each value
  # before checking it, so a bad value fails at plan time instead of at
  # helm install.
  validation {
    condition     = can(regex("^[^[:space:]]+$", try(trimspace(var.nfs.server), "")))
    error_message = "nfs.server must be non-empty and contain no whitespace (the chart's workspaceStorage.nfs.server guard)."
  }

  validation {
    condition     = startswith(try(trimspace(var.nfs.export), ""), "/")
    error_message = "nfs.export must be an absolute export path starting with \"/\", such as /scion/<hub_name> (the chart's workspaceStorage.nfs.export guard)."
  }

  validation {
    condition     = try(trimspace(var.nfs.pv_name), "") == "" || can(regex("^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$", try(trimspace(var.nfs.pv_name), "")))
    error_message = "nfs.pv_name must be empty or a Kubernetes object name: lower-case letters, digits, '-' and '.', starting and ending with a letter or digit (the chart's workspaceStorage.nfs.pvName guard)."
  }
}

variable "hub_run_as_uid" {
  description = "uid the hub process runs as (the chart's hub.securityContext.runAsUser, also rendered as the workspace share's uid). The NFS export must be owned by this uid, because the hub writes workspaces that agents later read. Single-source with agent-runtime-k8s's nfs_uid in the calling configuration."
  type        = number
  default     = 1000
  nullable    = false

  validation {
    condition     = var.hub_run_as_uid > 0
    error_message = "hub_run_as_uid must be greater than 0: the chart refuses root (hub.securityContext.runAsUser 0) because the hub always runs with runAsNonRoot."
  }
}

variable "hub_run_as_gid" {
  description = "gid the hub process runs as (the chart's hub.securityContext.runAsGroup, also rendered as the workspace share's gid). The NFS export must be owned by this gid, because the hub writes workspaces that agents later read. Single-source with agent-runtime-k8s's nfs_gid in the calling configuration."
  type        = number
  default     = 1000
  nullable    = false

  validation {
    condition     = var.hub_run_as_gid > 0
    error_message = "hub_run_as_gid must be greater than 0: the chart refuses root (hub.securityContext.runAsGroup 0), because files the hub writes to the share would be owned by group 0."
  }
}

variable "nfs_subpath_root" {
  description = "Relative directory on the share under which project trees live (the chart's workspaceStorage.nfs.subpathRoot, rendered as subpath_root). Single-sourced with agent-runtime-k8s's subpath_root in the hub root."
  type        = string
  default     = "projects"
  nullable    = false

  # Same rule as the chart's workspaceStorage.nfs.subpathRoot guard.
  validation {
    condition = (
      can(regex("^[^/[:space:]]+(/[^/[:space:]]+)*$", trimspace(var.nfs_subpath_root))) &&
      !can(regex("(^|/)\\.\\.?(/|$)", trimspace(var.nfs_subpath_root)))
    )
    error_message = "nfs_subpath_root must be a relative, clean path: no leading or trailing slash, no whitespace and no . or .. segments, such as projects (the chart's workspaceStorage.nfs.subpathRoot guard)."
  }
}

variable "nfs_mount_root" {
  description = "Absolute directory the share is mounted under (the chart's workspaceStorage.nfs.mountRoot, rendered as mount_root). It is a real path in the hub pod: the chart mounts the export at <mount_root>/<hub_name>, and the hub's /readyz returns 503 until that path exists."
  type        = string
  default     = "/mnt/scion-nfs"
  nullable    = false

  # Same rule as the chart's workspaceStorage.nfs.mountRoot guard.
  validation {
    condition = (
      can(regex("^(/[^/[:space:]]+)+$", trimspace(var.nfs_mount_root))) &&
      !can(regex("/\\.\\.?(/|$)", trimspace(var.nfs_mount_root)))
    )
    error_message = "nfs_mount_root must be an absolute, clean path: no trailing slash, no whitespace and no . or .. segments, such as /mnt/scion-nfs (the chart's workspaceStorage.nfs.mountRoot guard)."
  }
}

variable "nfs_homes" {
  description = "Agent home storage backend (the chart's workspaceStorage.nfs.homes): \"local\" (default, ephemeral in the pod) or \"nfs\" (per-agent directory on the NFS share; requires nfs.pv_name)."
  type        = string
  default     = "local"
  nullable    = false

  validation {
    condition     = contains(["local", "nfs"], var.nfs_homes)
    error_message = "nfs_homes must be \"local\" or \"nfs\" (the chart's workspaceStorage.nfs.homes guard)."
  }

  validation {
    condition     = var.nfs_homes != "nfs" || try(trimspace(var.nfs.pv_name), "") != ""
    error_message = "nfs_homes = \"nfs\" requires a non-empty nfs.pv_name (the chart's workspaceStorage.nfs.homes guard)."
  }
}

variable "nfs_homes_options" {
  description = "Operational knobs for NFS agent homes (the chart's workspaceStorage.nfs.homesOptions). Used only when nfs_homes is \"nfs\"."
  type = object({
    leaf                     = optional(string, "")
    stop_grace_seconds       = optional(number, 0)
    termination_wait_seconds = optional(number, 0)
    skeleton_max_bytes       = optional(number, 0)
  })
  default  = {}
  nullable = false

  validation {
    condition     = contains(["", "pod", "broker"], var.nfs_homes_options.leaf)
    error_message = "nfs_homes_options.leaf must be \"\", \"pod\", or \"broker\" (the chart's workspaceStorage.nfs.homesOptions.leaf guard)."
  }

  validation {
    condition = (
      var.nfs_homes_options.stop_grace_seconds >= 0 &&
      var.nfs_homes_options.termination_wait_seconds >= 0 &&
      var.nfs_homes_options.skeleton_max_bytes >= 0
    )
    error_message = "nfs_homes_options numeric fields must be non-negative (the chart's workspaceStorage.nfs.homesOptions guards)."
  }

  validation {
    condition = var.nfs_homes == "nfs" || (
      var.nfs_homes_options.leaf == "" &&
      var.nfs_homes_options.stop_grace_seconds == 0 &&
      var.nfs_homes_options.termination_wait_seconds == 0 &&
      var.nfs_homes_options.skeleton_max_bytes == 0
    )
    error_message = "nfs_homes_options may be set only when nfs_homes is \"nfs\" (the chart's workspaceStorage.nfs.homesOptions guard)."
  }
}

variable "agent_runtime_gke_mode" {
  description = "The chart's runtime.gke, rendered as runtimes.kubernetes.gke in the hub's settings.yaml: true turns on the Kubernetes runtime's GKE-specific features for agent pods (SecretProviderClass, GCS FUSE) and includes secretproviderclasses in the chart's RBAC; false writes resolved secrets into namespaced Kubernetes Secrets instead, matching hub-identity (which grants <hub>-agent no Secret Manager roles) and omitting secretproviderclasses from the chart's RBAC. GKE Autopilot scheduling tolerances stay active via auto-detection."
  type        = bool
  default     = false
  nullable    = false
}

variable "agent_sa_email" {
  description = "Optional user-managed agent GSA email (hub-identity's agent_sa_email) bound via Workload Identity to the default agent KSA. Passed to the chart as runtime.gcpServiceAccount so the embedded flat Kubernetes broker registers its detected gcpHostServiceAccountEmail without manual PATCH."
  type        = string
  default     = ""
  nullable    = false

  validation {
    condition = (
      var.agent_sa_email == "" || (
        can(regex("^[a-z][a-z0-9-]{4,28}[a-z0-9]@[a-z][a-z0-9-]{4,28}[a-z0-9]\\.iam\\.gserviceaccount\\.com$", var.agent_sa_email)) &&
        !can(regex("^service-[0-9]+@|@gcp-sa-", var.agent_sa_email))
      )
    )
    error_message = "agent_sa_email must be empty or a user-managed custom IAM service account (<name>@<project>.iam.gserviceaccount.com)."
  }
}

variable "port" {
  description = "Hub container port (the chart's hub.webPort). The NEG Service exposes this port, so NEG endpoints are pod IP:port."
  type        = number
  default     = 8080
}

# --- Database ---

variable "db_name" {
  description = "Postgres database name (cloudsql-database's db_name)."
  type        = string
}

variable "db_user" {
  description = "Postgres user (cloudsql-database's db_user)."
  type        = string
}

variable "db_password" {
  description = "Postgres password (cloudsql-database's db_password). Passed to the chart with set_sensitive only; it lands in the chart's settings Secret."
  type        = string
  sensitive   = true
}

variable "db_password_rotation" {
  description = "The root's db_password_rotation marker. The chart deliberately does not roll pods on a password-only change (its settings checksum excludes the credential), so this module puts the marker, never the password, in a pod annotation: changing the marker rotates the password and rolls the pods in the same apply. Empty adds no annotation."
  type        = string
  default     = ""
}

variable "sql_connection_name" {
  description = "Cloud SQL instance connection name (project:region:instance), the chart's cloudsql.instanceConnectionName."
  type        = string
}

# --- Chart ---

variable "chart_path" {
  description = "Path to the scion-hub Helm chart. Defaults to the in-repo chart."
  type        = string
  default     = null
}

variable "helm_timeout" {
  description = "Seconds Helm waits for the release to become ready. First boot runs schema migrations under a 300s startup-probe budget, plus image pull and Autopilot node provisioning."
  type        = number
  default     = 900
}

variable "boot_prerequisites" {
  description = "Real resource attributes (IDs, never module references) the hub pod must not start before, e.g. the hub GSA's Workload Identity grant and its project IAM grants. Recorded in a terraform_data the Helm release depends on, the same pattern as hub-cloudrun's boot_prerequisites."
  type        = map(string)
  default     = {}
}

variable "neg_zones" {
  description = "Zones written into the NEG Service's cloud.google.com/neg annotation (\"zones\"), so the GKE NEG controller creates a standalone NEG in each one even when it has no nodes. Must be the same list the front door reads NEGs from. Needs GKE 1.36.2-gke.3104000 or later."
  type        = list(string)

  validation {
    condition     = length(var.neg_zones) > 0 && !contains(var.neg_zones, "*")
    error_message = "neg_zones must list at least one explicit zone (no \"*\" wildcard: the front door reads one NEG per listed zone)."
  }
}

# --- High Availability & Separate Conduit Relay ---

variable "hub_replica_count" {
  description = "Number of Hub replicas (the chart's replicaCount). Default 1 leaves single-replica chart_values unchanged; > 1 provisions internal hop TLS (conduit.internalTls) so Hub replicas authenticate and encrypt the internal Conduit hop."
  type        = number
  default     = 1
  nullable    = false

  validation {
    condition     = var.hub_replica_count >= 1 && floor(var.hub_replica_count) == var.hub_replica_count
    error_message = "hub_replica_count must be an integer >= 1."
  }
}

variable "conduit_relay_mode" {
  description = "Conduit relay topology: \"in_process\" (default; each Hub pod runs its own relay) or \"external\" (separate --role relay Deployment with HMAC peer auth, internal TLS hop and dedicated KSA/GSA)."
  type        = string
  default     = "in_process"
  nullable    = false

  validation {
    condition     = contains(["in_process", "external"], var.conduit_relay_mode)
    error_message = "conduit_relay_mode must be \"in_process\" or \"external\"."
  }
}

variable "relay_replica_count" {
  description = "Number of separate Conduit Relay replicas when conduit_relay_mode is \"external\" (the chart's relay.replicaCount)."
  type        = number
  default     = 2
  nullable    = false

  validation {
    condition     = var.relay_replica_count >= 1 && floor(var.relay_replica_count) == var.relay_replica_count
    error_message = "relay_replica_count must be an integer >= 1."
  }
}

variable "enable_hub_pdb" {
  description = "Enable the Hub Deployment's PodDisruptionBudget (hub.pdb.enabled). Requires hub_replica_count >= 2."
  type        = bool
  default     = false
  nullable    = false

  validation {
    condition     = !var.enable_hub_pdb || var.hub_replica_count >= 2
    error_message = "enable_hub_pdb = true requires hub_replica_count >= 2."
  }
}

variable "enable_relay_pdb" {
  description = "Enable the Conduit Relay Deployment's PodDisruptionBudget when conduit_relay_mode is \"external\" (relay.pdb.enabled). Requires conduit_relay_mode = \"external\" and relay_replica_count >= 2."
  type        = bool
  default     = false
  nullable    = false

  validation {
    condition     = !var.enable_relay_pdb || (var.conduit_relay_mode == "external" && var.relay_replica_count >= 2)
    error_message = "enable_relay_pdb = true requires conduit_relay_mode = \"external\" and relay_replica_count >= 2."
  }
}

variable "relay_sa_email" {
  description = "Optional least-privilege Google service account email for Conduit Relay pods (hub-identity's relay_sa_email), bound via Workload Identity on relay.serviceAccount.gcpServiceAccount when conduit_relay_mode is \"external\"."
  type        = string
  default     = null
}

variable "relay_ksa_name" {
  description = "Kubernetes ServiceAccount name for separate Conduit Relay pods when conduit_relay_mode is \"external\"."
  type        = string
  default     = "scion-relay"
  nullable    = false
}

variable "relay_db_user" {
  description = "Optional dedicated Postgres user for Conduit Relay pods (cloudsql-database's relay_db_user). Null inherits var.db_user. When set and distinct from var.db_user, the chart also renders server.database.relay_role on the Hub so schema migration grants least-privilege PostgreSQL table permissions automatically."
  type        = string
  default     = null
}

variable "relay_db_password" {
  description = "Optional Postgres password for relay_db_user (sensitive), passed via set_sensitive as relay.database.password when manage_inline_relay is true and relay_db_user is non-null."
  type        = string
  default     = null
  sensitive   = true
}

variable "create_namespace" {
  description = "Create kubernetes_namespace_v1.system inside this module (true by default for standalone callers; set false when the calling configuration hoists the namespace to avoid cycles with modules/conduit-pki)."
  type        = bool
  default     = true
  nullable    = false
}

variable "namespace" {
  description = "Caller-supplied Kubernetes namespace (pass kubernetes_namespace_v1.system.metadata[0].name when create_namespace is false)."
  type        = string
  default     = null
}

variable "conduit_tls_secret_name" {
  description = "External Hub leaf TLS Secret name from modules/conduit-pki (<hub>-conduit-tls-hub). When non-null, this module skips inline TLS resource creation."
  type        = string
  default     = null
}

variable "conduit_peer_secret_name" {
  description = "External HMAC peer Secret name from modules/conduit-pki (<hub>-conduit-peer). When non-null, this module skips inline peer-secret creation."
  type        = string
  default     = null
}

variable "conduit_peer_secret_checksum" {
  description = "Plan-time-known rotation token hash from modules/conduit-pki, passed to conduit.peerSecretChecksum so Hub pods roll on peer-secret rotation."
  type        = string
  default     = ""
  nullable    = false
}

variable "conduit_server_name" {
  description = "Optional override for conduit.internalTls.serverName so the calling configuration can act as the single source of truth across conduit-pki, hub-gke, and relay-gke."
  type        = string
  default     = null
}

variable "manage_inline_relay" {
  description = "When conduit_relay_mode == \"external\", true keeps legacy inline relay pods inside scion-hub; false (default) passes relay.enabled = false and database.relayRole so modules/relay-gke manages the separate scion-relay release."
  type        = bool
  default     = false
  nullable    = false
}
