output "release_name" {
  description = "Helm release name for the separate Conduit Relay deployment (<hub>-scion-relay)."
  value       = helm_release.relay.name
}

output "release_revision" {
  description = "Helm release revision of helm_release.relay."
  value       = helm_release.relay.metadata.revision
}

output "chart_values" {
  description = "Every non-secret value handed to the scion-relay Helm chart (database.password goes through set_sensitive when db_auth == \"password\")."
  value       = local.chart_values
}

output "boot_prerequisites_keys" {
  description = "Sorted keys of boot_prerequisites passed into terraform_data.boot_prerequisites."
  value       = sort(keys(var.boot_prerequisites))
}
