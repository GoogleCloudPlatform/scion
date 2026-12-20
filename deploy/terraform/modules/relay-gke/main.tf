# Separate Scion Conduit Relay Deployment on GKE Autopilot, installed from
# deploy/helm/scion-relay as its own Helm release (<hub>-scion-relay) ordered
# after helm_release.hub via boot_prerequisites.

locals {
  release_name = "${var.hub_name}-scion-relay"
  chart_path   = coalesce(var.chart_path, "${path.module}/../../../helm/scion-relay")
  ca_secret    = coalesce(var.tls_ca_secret_name, var.tls_secret_name)

  chart_values = merge(
    {
      replicaCount = var.replicas

      image = {
        repository = var.image_repository
        digest     = var.image_digest
      }

      hubId          = var.hub_name
      hubInternalUrl = var.hub_internal_url
      publicUrl      = var.public_url

      shutdownGraceSeconds          = var.shutdown_grace_seconds
      terminationGracePeriodSeconds = var.termination_grace_period_seconds
      preStopSleepSeconds           = var.pre_stop_sleep_seconds
      lifetimeCapSeconds            = var.lifetime_cap_seconds

      internalTls = {
        port                 = var.tls_port
        existingSecret       = var.tls_secret_name
        caSecret             = local.ca_secret
        serverName           = var.server_name
        allowUnverifiedImage = true # relay-gke pins image.digest
      }

      peerSecret = merge(
        {
          existingSecret = var.peer_secret_name
          key            = var.peer_secret_key
        },
        var.peer_secret_checksum != "" ? {
          checksum = var.peer_secret_checksum
        } : {},
      )

      observability = merge(
        {
          metricsEnabled = var.metrics_enabled
          gcpProjectId   = var.project_id
        },
        var.otel_endpoint != "" ? {
          otelEndpoint = var.otel_endpoint
        } : {},
      )

      database = {
        driver       = "postgres"
        auth         = var.db_auth
        name         = var.db_name
        user         = var.db_user
        maxOpenConns = var.db_max_open_conns
      }

      cloudsql = {
        enabled                = true
        instanceConnectionName = var.sql_connection_name
        privateIp              = true
      }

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
    var.enable_pdb ? {
      pdb = {
        enabled = true
      }
      } : (var.replicas > 1 ? {
        pdb = {
          enabled = false
        }
    } : {}),
    var.db_auth == "password" && var.db_password_rotation != "" ? {
      podAnnotations = {
        "scion.dev/db-password-rotation" = var.db_password_rotation
      }
    } : {},
  )
}

# Carries var.boot_prerequisites (real resource attributes, including
# module.hub_gke.hub_release_revision) so helm_release.relay waits for Hub
# migrations and relay_role grants before starting.
resource "terraform_data" "boot_prerequisites" {
  input = var.boot_prerequisites
}

resource "helm_release" "relay" {
  name      = local.release_name
  namespace = var.namespace
  chart     = local.chart_path

  values = [yamlencode(local.chart_values)]

  set_sensitive = var.db_auth == "password" ? [
    {
      name  = "database.password"
      value = var.db_password
      type  = "string"
    },
  ] : []

  # cleanup_on_fail deletes newly created resources introduced during a failed
  # UPGRADE (action.Upgrade); it does not run on a failed initial install
  # (action.Install — handled by the CD pre-apply cleanup step or manual
  # helm uninstall). atomic = true is intentionally omitted so relay upgrades
  # never auto-roll back out of step with Hub schema migrations (DowngradeFloor).
  wait            = true
  timeout         = var.helm_timeout
  cleanup_on_fail = true

  depends_on = [
    terraform_data.boot_prerequisites,
  ]
}

# --- Operational Guardrail Checks (Terraform 1.9.8 plan-time-known inputs) ---

check "relay_image_matches_hub" {
  assert {
    condition     = var.allow_version_skew || var.image_digest == var.hub_image_digest
    error_message = "Relay image_digest (${var.image_digest}) differs from hub_image_digest (${var.hub_image_digest}). Pin matching digests or set allow_version_skew = true for an intentional skew."
  }
}

check "relay_replicas_ha" {
  assert {
    condition     = var.replicas >= 2
    error_message = "Relay replicas is ${var.replicas}; >= 2 replicas are recommended for HA failover during rolling updates or node drains."
  }
}

check "lifetime_cap_below_lb_timeout" {
  assert {
    condition     = (var.lifetime_cap_seconds == 0 ? 3500 : var.lifetime_cap_seconds) < var.lb_backend_timeout_sec
    error_message = "Effective relay lifetime_cap (${var.lifetime_cap_seconds == 0 ? 3500 : var.lifetime_cap_seconds}s; 0 uses binary default 3500s) must be strictly below lb_backend_timeout_sec (${var.lb_backend_timeout_sec}s) so Conduit reconnects cleanly before the LB drops idle/long-lived streams."
  }
}

check "connection_budget" {
  assert {
    condition     = var.hub_replica_count * var.hub_db_max_open_conns + var.replicas * (var.db_max_open_conns + 1) <= var.max_connections_budget
    error_message = "Estimated PostgreSQL connections (${var.hub_replica_count * var.hub_db_max_open_conns + var.replicas * (var.db_max_open_conns + 1)}, including +1 LISTEN connection per relay replica) exceed max_connections_budget (${var.max_connections_budget})."
  }
}
