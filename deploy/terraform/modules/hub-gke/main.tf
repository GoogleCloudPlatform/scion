# One Scion hub on the shared GKE Autopilot cluster, installed from the
# in-repo Helm chart (deploy/helm/scion-hub).
#
# Front-door contract: from the front door this module takes only
# var.public_url and var.iap_audience. It never references any other
# attribute of the load balancer, so another front that produces the same two
# values can replace it.
#
# Ordering within the root (one apply):
#   1. kubernetes_service_v1.neg (this module) -> GKE creates the zonal NEGs
#   2. the front door reads the NEGs (via the neg_name output, unknown until
#      the Service exists)
#   3. the front door's backend service -> iap_audience
#   4. helm_release.hub (this module), which needs iap_audience

locals {
  namespace        = coalesce(var.namespace, "${var.hub_name}-system")
  system_namespace = var.create_namespace ? kubernetes_namespace_v1.standalone_system[0].metadata[0].name : local.namespace
  release_name     = var.hub_name
  neg_name         = "${var.hub_name}-hub-neg"
  chart_path       = coalesce(var.chart_path, "${path.module}/../../../helm/scion-hub")

  # The chart's selector labels: a tested, stable contract of the chart
  # (scion-hub.selectorLabels). name is the chart name (no nameOverride is
  # set below); instance is the release name.
  selector_labels = {
    "app.kubernetes.io/name"     = "scion-hub"
    "app.kubernetes.io/instance" = local.release_name
  }

  # Session secret key the chart reads from auth.existingSecret (its
  # default for auth.existingSecretKey).
  session_secret_key = "SCION_SERVER_SESSION_SECRET"

  hub_installed = var.iap_oauth_client_id != null

  conduit_external_relay    = var.conduit_relay_mode == "external"
  conduit_hop_tls_enabled   = var.hub_replica_count > 1 || local.conduit_external_relay
  create_inline_conduit_tls = local.hub_installed && local.conduit_hop_tls_enabled && var.conduit_tls_secret_name == null

  # Mirrors scion-hub.fullname for release name = var.hub_name (3..16 chars, so
  # never hits the >63-char truncation branch). Used as the leaf cert SAN and
  # passed explicitly as conduit.internalTls.serverName so the certificate and
  # the chart's internal Service (<fullname>-relay.<namespace>.svc) agree by
  # construction.
  chart_fullname = (
    strcontains(local.release_name, "scion-hub") && !endswith(local.release_name, "-scion-hub")
    ? local.release_name
    : "${local.release_name}-scion-hub"
  )
  conduit_tls_server_name  = coalesce(var.conduit_server_name, "${local.chart_fullname}-relay.${local.namespace}.svc")
  conduit_tls_secret_name  = coalesce(var.conduit_tls_secret_name, "${var.hub_name}-conduit-tls")
  conduit_peer_secret_name = coalesce(var.conduit_peer_secret_name, "${var.hub_name}-conduit-peer")

  # Same rules as hub-cloudrun's artifacts bucket: noncurrent ARCHIVED
  # versions expire after 30 days, stalled multipart uploads are aborted
  # after 7 days, and abandoned large-upload staging objects under
  # uploads-staging/ expire after 8 days (ptone/scion#8654 §3.13, ptone
  # decision p4-staging-lifecycle-age: must exceed the 7d maximum
  # uploads.session_max_lifetime while the hub sweeper remains the primary
  # cleanup). See that module for why no blanket rule touches CURRENT
  # objects and why with_state = "ANY" is spelled out.
  artifacts_lifecycle_rules = [
    {
      condition = { with_state = "ARCHIVED", age = 30 }
      action    = { type = "Delete" }
    },
    {
      condition = { with_state = "ANY", age = 7 }
      action    = { type = "AbortIncompleteMultipartUpload" }
    },
    {
      # Backstop only (hub upload-session-sweep is primary cleanup); age = 8
      # exceeds the 7d max uploads.session_max_lifetime (ptone decision
      # p4-staging-lifecycle-age).
      condition = { with_state = "ANY", age = 8, matches_prefix = ["uploads-staging/"] }
      action    = { type = "Delete" }
    },
  ]

  # Every non-secret chart value, typed. The DB password is the only value
  # not in here; it goes through set_sensitive on the release. Exposed as
  # the chart_values output, so tests and operators can read exactly what
  # was handed to Helm.
  chart_values = merge(
    {
      image = {
        repository = var.image_repository
        digest     = var.image_digest
      }

      hub = merge(
        {
          hubId       = var.hub_name
          baseUrl     = var.public_url
          adminEmails = var.admin_emails
          webPort     = var.port
          # Only these two keys: the chart's other hub.securityContext settings
          # are fixed in its templates, and Helm merges this map with the
          # chart's defaults.
          securityContext = {
            runAsUser  = var.hub_run_as_uid
            runAsGroup = var.hub_run_as_gid
          }
        },
        var.db_password_rotation == "" ? {} : {
          podAnnotations = {
            "scion.dev/db-password-rotation" = var.db_password_rotation
          }
        },
        # Only when enabled, so existing hubs' values stay byte-identical by
        # default (the chart's own defaults are "" and false). hub.hubClass =
        # "test" is required by the chart whenever hub.testIdentities.enabled is
        # true; split into two merge maps so each conditional unifies with {} as
        # a homogeneous map. Unrelated to test login, which the chart does not
        # offer.
        var.test_identities_enabled ? {
          hubClass = "test"
        } : {},
        var.test_identities_enabled ? {
          testIdentities = {
            enabled = true
          }
        } : {},
        var.enable_hub_pdb ? {
          pdb = {
            enabled = true
          }
          } : (var.hub_replica_count > 1 ? {
            pdb = {
              enabled = false
            }
        } : {}),
        var.public_ingress_url != null && var.public_ingress_url != "" ? {
          publicIngress = {
            url = var.public_ingress_url
          }
        } : {},
      )

      serviceAccount = {
        create            = true
        name              = var.ksa_name
        gcpServiceAccount = var.hub_sa_email
      }

      rbac = {
        create = true
      }

      runtime = {
        namespace         = var.runtime_namespace
        gke               = var.agent_runtime_gke_mode
        gcpServiceAccount = var.agent_sa_email
      }

      agents = {
        imageRegistry = var.image_registry
      }

      database = merge(
        {
          driver = "postgres"
          auth   = "password"
          name   = var.db_name
          user   = var.db_user
        },
        local.conduit_external_relay && !var.manage_inline_relay && var.relay_db_user != null ? {
          relayRole = var.relay_db_user
        } : {},
      )

      cloudsql = {
        enabled                = true
        instanceConnectionName = var.sql_connection_name
        # The instance created by modules/cloudsql-instance has no public IP, and
        # the GKE cluster is VPC-native on the same privately connected network,
        # so the proxy must connect over the private IP.
        privateIp = true
      }

      storage = {
        provider = "gcs"
        bucket   = google_storage_bucket.artifacts.name
      }

      secrets = {
        backend = "gcpsm"
        gcpsm = {
          projectId = var.project_id
        }
      }

      auth = {
        mode = "proxy"
        proxy = {
          provider = "iap"
          iap = {
            audience = var.iap_audience
          }
        }
        transport = {
          mode           = "iap"
          oidcAudience   = var.iap_oauth_client_id
          platformAuthSa = var.transport_sa_email
        }
        existingSecret = local.session_secret_name
      }

      workspaceStorage = {
        nfs = merge(
          {
            enabled     = true
            server      = var.nfs.server
            export      = var.nfs.export
            mountRoot   = var.nfs_mount_root
            shareId     = var.hub_name
            pvName      = var.nfs.pv_name
            subpathRoot = var.nfs_subpath_root
          },
          var.nfs_homes == "nfs" ? { homes = "nfs" } : {},
          (
            var.nfs_homes == "nfs" && (
              var.nfs_homes_options.leaf != "" ||
              var.nfs_homes_options.stop_grace_seconds > 0 ||
              var.nfs_homes_options.termination_wait_seconds > 0 ||
              var.nfs_homes_options.skeleton_max_bytes > 0
            )
            ) ? {
            homesOptions = merge(
              var.nfs_homes_options.leaf != "" ? { leaf = var.nfs_homes_options.leaf } : {},
              var.nfs_homes_options.stop_grace_seconds > 0 ? { stopGraceSeconds = var.nfs_homes_options.stop_grace_seconds } : {},
              var.nfs_homes_options.termination_wait_seconds > 0 ? { terminationWaitSeconds = var.nfs_homes_options.termination_wait_seconds } : {},
              var.nfs_homes_options.skeleton_max_bytes > 0 ? { skeletonMaxBytes = var.nfs_homes_options.skeleton_max_bytes } : {},
            )
          } : {},
        )
      }
    },
    var.hub_replica_count > 1 ? {
      replicaCount = var.hub_replica_count
    } : {},
    (local.conduit_hop_tls_enabled && !local.conduit_external_relay) ? {
      conduit = {
        internalTls = {
          enabled              = true
          existingSecret       = local.conduit_tls_secret_name
          serverName           = local.conduit_tls_server_name
          allowUnverifiedImage = true # hub-gke pins image.digest, which the chart cannot version-check
        }
      }
    } : {},
    local.conduit_external_relay ? {
      conduit = merge(
        {
          relayMode          = "external"
          peerAuth           = "hmac"
          existingPeerSecret = local.conduit_peer_secret_name
          internalTls = {
            enabled              = true
            existingSecret       = local.conduit_tls_secret_name
            serverName           = local.conduit_tls_server_name
            allowUnverifiedImage = true # hub-gke pins image.digest, which the chart cannot version-check
          }
        },
        var.conduit_peer_secret_checksum != "" ? {
          peerSecretChecksum = var.conduit_peer_secret_checksum
        } : {},
      )
    } : {},
    local.conduit_external_relay && !var.manage_inline_relay ? {
      relay = {
        enabled = false
      }
    } : {},
    local.conduit_external_relay && var.manage_inline_relay ? {
      relay = merge(
        {
          enabled      = true
          replicaCount = var.relay_replica_count
          serviceAccount = merge(
            {
              create = true
              name   = var.relay_ksa_name
            },
            var.relay_sa_email != null ? {
              gcpServiceAccount = var.relay_sa_email
            } : {},
          )
        },
        var.enable_relay_pdb ? {
          pdb = {
            enabled = true
          }
          } : (var.relay_replica_count > 1 ? {
            pdb = {
              enabled = false
            }
        } : {}),
        var.relay_db_user != null ? {
          database = {
            user = var.relay_db_user
          }
        } : {},
        var.db_password_rotation != "" ? {
          podAnnotations = {
            "scion.dev/db-password-rotation" = var.db_password_rotation
          }
        } : {},
      )
    } : {},
  )

  session_secret_name = "${var.hub_name}-session"
}

# --- Namespace (standalone callers only) ---
# configurations/hub-gke hoists kubernetes_namespace_v1.system to the root
# (with a moved block from module.hub_gke.kubernetes_namespace_v1.system) to
# keep the namespace -> conduit_pki -> hub_gke -> relay_gke DAG acyclic.
resource "kubernetes_namespace_v1" "standalone_system" {
  count = var.create_namespace ? 1 : 0

  metadata {
    name = local.namespace
  }
}

# --- NEG Service ---
#
# Terraform owns the Service that carries the NEG annotation, not the chart,
# so the front door can depend on it without depending on the Helm release
# (which itself needs the front door's iap_audience). It selects the chart's
# pods by the chart's selector labels. ClusterIP is all a standalone NEG
# needs. The NEG controller adds a cloud.google.com/neg-status annotation
# back onto this Service; the root's kubernetes provider ignores it.
#
# "zones" pre-provisions a NEG in every listed zone, with or without nodes
# there. Without it the controller creates NEGs only in zones that have
# nodes, and the front door's per-zone NEG reads fail for the others. Needs
# GKE 1.36.2-gke.3104000 or later (the calling configuration checks); a
# malformed value makes the controller silently fall back to nodes-only
# zones, with only a Warning event on this Service.
# https://docs.cloud.google.com/kubernetes-engine/docs/how-to/standalone-neg
resource "kubernetes_service_v1" "neg" {
  metadata {
    name      = "${var.hub_name}-neg"
    namespace = local.system_namespace

    annotations = {
      "cloud.google.com/neg" = jsonencode({
        exposed_ports = {
          (tostring(var.port)) = {
            name = local.neg_name
          }
        }
        zones = var.neg_zones
      })
    }
  }

  spec {
    type     = "ClusterIP"
    selector = local.selector_labels

    port {
      name        = "http"
      port        = var.port
      target_port = var.port
      protocol    = "TCP"
    }
  }
}

# --- Session secret ---
#
# Generated once and kept in state; it does not rotate on helm upgrade (the
# chart refuses to generate one for that reason). Only the release reads it,
# so it is gated with the release.
resource "random_password" "session" {
  count = local.hub_installed ? 1 : 0

  length  = 64
  special = false
}

resource "kubernetes_secret_v1" "session" {
  count = local.hub_installed ? 1 : 0

  metadata {
    name      = local.session_secret_name
    namespace = local.system_namespace
  }

  data = {
    (local.session_secret_key) = one(random_password.session[*].result)
  }

  type = "Opaque"
}

# --- Conduit internal hop TLS & external relay peer secret ---
#
# Provisioned when hub_replica_count > 1 or conduit_relay_mode == "external".
# The leaf certificate carries SAN <fullname>-relay.<namespace>.svc (matching
# conduit.internalTls.serverName and the chart's internal Service), signed by a
# per-hub CA stored alongside tls.crt/tls.key in kubernetes_secret_v1.conduit_tls.
resource "tls_private_key" "conduit_ca" {
  count = local.create_inline_conduit_tls ? 1 : 0

  algorithm   = "ECDSA"
  ecdsa_curve = "P256"
}

resource "tls_self_signed_cert" "conduit_ca" {
  count = local.create_inline_conduit_tls ? 1 : 0

  private_key_pem   = tls_private_key.conduit_ca[0].private_key_pem
  is_ca_certificate = true

  subject {
    common_name = "${var.hub_name}-conduit-ca"
  }

  validity_period_hours = 87600 # 10 years
  early_renewal_hours   = 2160  # 90 days

  allowed_uses = [
    "cert_signing",
    "crl_signing",
  ]
}

resource "tls_private_key" "conduit_leaf" {
  count = local.create_inline_conduit_tls ? 1 : 0

  algorithm   = "ECDSA"
  ecdsa_curve = "P256"
}

resource "tls_cert_request" "conduit_leaf" {
  count = local.create_inline_conduit_tls ? 1 : 0

  private_key_pem = tls_private_key.conduit_leaf[0].private_key_pem

  subject {
    common_name = local.conduit_tls_server_name
  }

  dns_names = [
    local.conduit_tls_server_name,
    "${local.conduit_tls_server_name}.cluster.local",
  ]
}

resource "tls_locally_signed_cert" "conduit_leaf" {
  count = local.create_inline_conduit_tls ? 1 : 0

  cert_request_pem   = tls_cert_request.conduit_leaf[0].cert_request_pem
  ca_private_key_pem = tls_private_key.conduit_ca[0].private_key_pem
  ca_cert_pem        = tls_self_signed_cert.conduit_ca[0].cert_pem

  validity_period_hours = 8760 # 1 year
  early_renewal_hours   = 720  # 30 days

  allowed_uses = [
    "key_encipherment",
    "digital_signature",
    "server_auth",
    "client_auth",
  ]
}

resource "kubernetes_secret_v1" "conduit_tls" {
  count = local.create_inline_conduit_tls ? 1 : 0

  metadata {
    name      = local.conduit_tls_secret_name
    namespace = local.system_namespace
  }

  data = {
    "tls.crt" = tls_locally_signed_cert.conduit_leaf[0].cert_pem
    "tls.key" = tls_private_key.conduit_leaf[0].private_key_pem
    "ca.crt"  = tls_self_signed_cert.conduit_ca[0].cert_pem
  }

  type = "kubernetes.io/tls"
}

# --- Artifacts bucket ---
#
# Not gated on the release: it is durable storage, and creating it on the
# first apply surfaces a global bucket-name collision before anything else
# depends on the name.
resource "google_storage_bucket" "artifacts" {
  project                     = var.project_id
  name                        = "${var.project_id}-${var.hub_name}-artifacts"
  location                    = var.region
  uniform_bucket_level_access = true

  versioning {
    enabled = true
  }

  dynamic "lifecycle_rule" {
    for_each = local.artifacts_lifecycle_rules
    content {
      condition {
        with_state     = lifecycle_rule.value.condition.with_state
        age            = lifecycle_rule.value.condition.age
        matches_prefix = try(lifecycle_rule.value.condition.matches_prefix, null)
      }
      action {
        type = lifecycle_rule.value.action.type
      }
    }
  }
}

resource "google_storage_bucket_iam_member" "hub_object_admin" {
  bucket = google_storage_bucket.artifacts.name
  role   = "roles/storage.objectAdmin"
  member = "serviceAccount:${var.hub_sa_email}"
}

# --- Release ---

# Carries var.boot_prerequisites (real resource IDs) so the release waits for
# them, without a module-level depends_on that would defer every resource in
# this module (see hub-cloudrun's boot_prerequisites for that history).
resource "terraform_data" "boot_prerequisites" {
  input = var.boot_prerequisites
}

# The chart refuses to render without auth.transport.oidcAudience on this
# shape, so with no client ID there is no release at all, rather than a
# release that fails to render. hub_installed reports which case a plan is
# in. The warning-level check for it (transport_audience_configured) lives in
# the calling configuration, where the operator sets the variable: a check
# inside a child module cannot be named in a root test's expect_failures.
resource "helm_release" "hub" {
  count = local.hub_installed ? 1 : 0

  name      = local.release_name
  namespace = local.system_namespace
  chart     = local.chart_path

  values = [yamlencode(local.chart_values)]

  set_sensitive = concat(
    [
      {
        name  = "database.password"
        value = var.db_password
        type  = "string"
      },
    ],
    local.conduit_external_relay && var.manage_inline_relay && var.relay_db_user != null ? [
      {
        name  = "relay.database.password"
        value = var.relay_db_password
        type  = "string"
      },
    ] : [],
  )

  # cleanup_on_fail deletes newly created resources introduced during a failed
  # UPGRADE (action.Upgrade); it does not run on a failed initial install
  # (action.Install — handled by the CD pre-apply cleanup step or manual
  # helm uninstall). atomic = true is intentionally omitted because automatic
  # rollback after one-way DB migrations would boot an older binary against a
  # newer schema (DowngradeFloor).
  wait            = true
  timeout         = var.helm_timeout
  cleanup_on_fail = true

  depends_on = [
    kubernetes_secret_v1.session,
    kubernetes_secret_v1.conduit_tls,
    google_storage_bucket_iam_member.hub_object_admin,
    terraform_data.boot_prerequisites,
  ]
}
