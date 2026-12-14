output "public_url" {
  description = "The hub's URL (https://<hostname>)."
  value       = module.hub_lb.public_url
}

output "iap_audience" {
  description = "The IAP JWT audience the hub verifies (/projects/<number>/global/backendServices/<id>)."
  value       = module.hub_lb.iap_audience
}

output "lb_ip" {
  value = module.hub_lb.lb_ip
}

output "dns_record" {
  description = "Create this record in your external DNS. The managed certificate stays PROVISIONING until it resolves."
  value       = module.hub_lb.dns_record
}

output "public_ingress_url" {
  description = "The non-IAP public ingress URL (https://<public_ingress_hostname>), or null when public_ingress_hostname is empty."
  value       = module.hub_lb.public_ingress_url
}

output "public_ingress_dns_record" {
  description = "Create this record in your external DNS when public_ingress_hostname is set, or null when unset."
  value       = module.hub_lb.public_ingress_dns_record
}

output "hub_installed" {
  description = "false means iap_oauth_client_id is unset and the hub itself (helm_release) was skipped. See the README's \"First install\"."
  value       = module.hub_gke.hub_installed
}

output "backend_service" {
  description = "Backend service name, timeout and health-check path."
  value       = module.hub_lb.backend_service
}

output "hub_image" {
  description = "The hub image the chart runs, repository@digest."
  value       = "${module.hub_gke.chart_values.image.repository}@${module.hub_gke.chart_values.image.digest}"
}

output "chart_values" {
  description = "Every non-secret value handed to the scion-hub chart."
  value       = module.hub_gke.chart_values
}

output "hub_namespace" {
  description = "Namespace of the hub's release and NEG Service (<hub_name>-system)."
  value       = module.hub_gke.namespace
}

output "agent_namespace" {
  description = "Namespace agent pods run in (<hub_name>)."
  value       = module.agent_runtime_k8s.namespace
}

output "hub_rbac_created_by_terraform" {
  description = "Whether agent-runtime-k8s created the hub Role/RoleBinding. Always false here: the chart owns the hub's RBAC."
  value       = module.agent_runtime_k8s.hub_rbac_created
}

output "bucket_name" {
  value = module.hub_gke.bucket_name
}

output "neg_zones" {
  description = "Zones the hub's NEGs are created in (the NEG annotation's \"zones\") and read from: always the cluster's node_locations."
  value       = local.neg_zones
}

# This hub's workspace share as the hub sees it. Its preconditions require it
# to be the share agent_runtime_k8s built: the hub mounts <server>:<export> at
# <mount_root>/<share_id> and agents mount the claim by subPath, so the hub and
# agents see one tree only when share_id is the agent namespace and the last
# segment of the export, and pv_name is the claim agent_runtime_k8s creates.
# With backend nfs the hub's /readyz stays 503 until that mount exists, so a
# mismatch here is a hub that never becomes ready. Output preconditions fail
# the plan (a check block would only warn) and add nothing to state.
output "nfs_workspace" {
  description = "This hub's NFS workspace share: { share_id, export, pv_name, mount_path }. mount_path is where the chart mounts the export in the hub pod (<mount_root>/<share_id>), the path the hub's /readyz checks."
  value = {
    share_id   = module.hub_gke.chart_values.workspaceStorage.nfs.shareId
    export     = module.hub_gke.chart_values.workspaceStorage.nfs.export
    pv_name    = module.hub_gke.chart_values.workspaceStorage.nfs.pvName
    mount_path = "${module.hub_gke.chart_values.workspaceStorage.nfs.mountRoot}/${module.hub_gke.chart_values.workspaceStorage.nfs.shareId}"
  }

  # An empty server and a relative export are refused earlier, by hub-gke's
  # nfs variable validations (modules/hub-gke/tests covers them).
  precondition {
    condition = (
      module.hub_gke.chart_values.workspaceStorage.nfs.shareId == module.agent_runtime_k8s.namespace &&
      endswith(module.hub_gke.chart_values.workspaceStorage.nfs.export, "/${module.hub_gke.chart_values.workspaceStorage.nfs.shareId}") &&
      module.hub_gke.chart_values.workspaceStorage.nfs.pvName == module.agent_runtime_k8s.pvc_name &&
      module.agent_runtime_k8s.pvc_name == "${module.hub_gke.chart_values.workspaceStorage.nfs.shareId}-nfs"
    )
    error_message = "the hub's NFS shareId \"${module.hub_gke.chart_values.workspaceStorage.nfs.shareId}\" must equal the agent namespace (\"${module.agent_runtime_k8s.namespace}\") and the last segment of the export (\"${module.hub_gke.chart_values.workspaceStorage.nfs.export}\"), and pvName (\"${module.hub_gke.chart_values.workspaceStorage.nfs.pvName}\") must be the agent claim \"<shareId>-nfs\" (\"${module.agent_runtime_k8s.pvc_name}\"). Otherwise the hub and agents do not see the same workspace tree."
  }
}

output "test_runner_uat_email" {
  description = "Email of <hub>-uat (modules/hub-test-runner). null unless test_runner.enabled."
  value       = one(module.hub_test_runner[*].uat_email)
}

output "test_runner_uat_unique_id" {
  description = "Unique ID of <hub>-uat. null unless test_runner.enabled."
  value       = one(module.hub_test_runner[*].uat_unique_id)
}

output "test_runner_issuer_email" {
  description = "Email of <hub>-issuer (modules/hub-test-runner). null unless test_runner.enabled."
  value       = one(module.hub_test_runner[*].issuer_email)
}

output "test_runner_issuer_unique_id" {
  description = "Unique ID of <hub>-issuer. null unless test_runner.enabled."
  value       = one(module.hub_test_runner[*].issuer_unique_id)
}

output "relay_sa_email" {
  description = "Email of <hub>-relay GSA (modules/hub-identity). null unless conduit_relay_mode is \"external\"."
  value       = module.hub_identity.relay_sa_email
}

output "relay_chart_values" {
  description = "Every non-secret value handed to the scion-relay chart (modules/relay-gke), or null unless conduit_relay_mode is \"external\" and iap_oauth_client_id is set."
  value       = one(module.relay_gke[*].chart_values)
}

output "relay_release_name" {
  description = "Helm release name of the separate Conduit Relay deployment (<hub>-scion-relay), or null unless external relay is installed."
  value       = one(module.relay_gke[*].release_name)
}

output "hub_release_revision" {
  description = "Helm release revision of helm_release.hub, or null when hub_installed is false."
  value       = module.hub_gke.hub_release_revision
}

output "conduit_server_name" {
  description = "Single-source-of-truth internal Conduit TLS server_name shared by conduit-pki, hub-gke, and relay-gke in external relay mode (null in in_process mode)."
  value       = local.external_relay ? local.conduit_server_name : null
}

output "health_check_firewall" {
  description = "Health-check firewall rule serving this hub: shared-infra's <shared_prefix>-allow-lb-hc (verified at plan time) by default, or the opt-in per-hub <hub_name>-hub-allow-lb-hc."
  value       = length(data.http.shared_health_check) == 1 ? "${var.shared_prefix}-allow-lb-hc" : "${var.hub_name}-hub-allow-lb-hc"
}
