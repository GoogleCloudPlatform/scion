output "hub_sa_email" {
  description = "Hub (Cloud Run runtime) service account email."
  value       = google_service_account.hub.email
}

output "hub_sa_unique_id" {
  description = "Hub SA's numeric unique_id. Not secret. The hub's k8s client falls back to pkg/k8s/client.go's fallbackToGCEAuth (the kubeconfig names the gke-gcloud-auth-plugin exec, which the image doesn't have), and that fallback requests only the cloud-platform scope, not userinfo.email — so GKE identifies the caller by this numeric ID instead of the SA's email. agent-runtime-k8s's RoleBinding needs a second subject on this value or every hub API call to the cluster is denied as an unrecognized User."
  value       = google_service_account.hub.unique_id
}

output "transport_sa_email" {
  description = "Transport service account email (mints IAP OIDC tokens for agents)."
  value       = google_service_account.transport.email
}

output "agent_sa_email" {
  description = "Agent pod service account email (bound via Workload Identity in agent-runtime-k8s)."
  value       = google_service_account.agent.email
}

output "hub_iam_grants" {
  description = "All hub-SA IAM grant resources' .id values, bundled purely as a depends_on handle — hub-cloudrun's time_sleep.iam_propagation depends on this list, so a Cloud Run revision can't boot before these grants have had time to propagate. Deliberately .id (list(string)), not the whole resource objects: google_project_iam_member and google_service_account_iam_member have different attribute shapes (e.g. project vs. service_account_id), so a list(any) of the full objects fails type unification at the consuming module's typed variable boundary with \"all list elements must have the same type\" — reproduced credential-free with two different hashicorp/random resource types before fixing. .id still carries the same dependency edge as the full object would."
  value = [
    google_project_iam_member.hub_secretmanager_admin_hub_prefixed.id,
    google_project_iam_member.hub_cloudsql_client.id,
    google_project_iam_member.hub_cloudsql_instance_user.id,
    google_project_iam_member.hub_container_cluster_viewer.id,
    google_project_iam_member.hub_logging_log_writer.id,
    google_service_account_iam_member.hub_mints_transport_tokens.id,
    google_service_account_iam_member.hub_mints_own_tokens.id,
  ]
}

output "hub_iam_condition_expression_prefixed" {
  description = "The hub-prefixed secret-name prefix (ptone/scion#2152) used in the conditioned secretmanager.admin grant covering hub, user, and project scope alike, exposed only so hub-cloudrun's time_sleep can trigger a fresh wait if this expression ever changes (e.g. hub_name changes) — not meant for any other use."
  value       = local.hub_prefixed_secret_prefix
}

output "hub_workload_identity_member" {
  description = "The Workload Identity member granted roles/iam.workloadIdentityUser on the hub GSA (\"serviceAccount:<project>.svc.id.goog[<ns>/<ksa>]\"), or null when hub_workload_identity_ksa is unset. A real resource attribute, so a consumer that must not start before the grant exists (hub-gke's boot_prerequisites) gets a genuine dependency edge from it."
  value       = one(google_service_account_iam_member.hub_workload_identity_user[*].member)
}

output "relay_sa_email" {
  description = "Separate Conduit Relay GSA email (\"<hub_name>-relay@...\"), or null when enable_relay_identity is false."
  value       = one(google_service_account.relay[*].email)
}

output "relay_iam_grants" {
  description = "All relay-SA IAM grant resource .id values for boot_prerequisites dependency wiring (empty list when enable_relay_identity is false)."
  value = concat(
    google_project_iam_member.relay_cloudsql_client[*].id,
    google_project_iam_member.relay_cloudsql_instance_user[*].id,
    google_project_iam_member.relay_logging_log_writer[*].id,
    google_project_iam_member.relay_monitoring_metric_writer[*].id,
  )
}

output "relay_workload_identity_member" {
  description = "Workload Identity member granted roles/iam.workloadIdentityUser on the relay GSA, or null when disabled."
  value       = one(google_service_account_iam_member.relay_workload_identity_user[*].member)
}

output "hub_sa_minting_enabled" {
  description = "Whether the hub SA holds the opt-in project-level roles/iam.serviceAccountAdmin grant for service account minting (var.hub_sa_minting)."
  value       = length(google_project_iam_member.hub_sa_minting) == 1
}
