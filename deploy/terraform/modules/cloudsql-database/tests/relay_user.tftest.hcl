# Plan-mode coverage for optional Conduit Relay Cloud SQL user (enable_relay_user,
# default CLOUD_IAM_SERVICE_ACCOUNT vs legacy BUILT_IN fallback).
mock_provider "google" {}
mock_provider "random" {}

variables {
  project_id          = "tfha-test-project"
  instance_name       = "tfha-pg"
  hub_name            = "tfha-gke-h3"
  hub_sa_email        = "tfha-gke-h3-hub@tfha-test-project.iam.gserviceaccount.com"
  sql_connection_name = "tfha-test-project:us-central1:tfha-pg"
}

run "default_creates_no_relay_db_user" {
  command = plan

  assert {
    condition     = length(google_sql_user.relay) == 0 && length(random_password.relay_db) == 0
    error_message = "enable_relay_user defaults to false and must create no relay SQL user or password."
  }

  assert {
    condition = (
      output.relay_db_user == null &&
      nonsensitive(output.relay_db_password) == null &&
      output.relay_password_secret_id == null &&
      output.relay_dsn_secret_id == null &&
      output.relay_dsn_secret_version == null
    )
    error_message = "all relay outputs must be null when enable_relay_user is false."
  }
}

run "enable_relay_user_iam_default_omits_password_and_secrets" {
  command = plan

  variables {
    enable_relay_user = true
    relay_sa_email    = "tfha-gke-h3-relay@tfha-test-project.iam.gserviceaccount.com"
  }

  assert {
    condition = (
      var.relay_user_type == "CLOUD_IAM_SERVICE_ACCOUNT" &&
      length(google_sql_user.relay) == 1 &&
      google_sql_user.relay[0].type == "CLOUD_IAM_SERVICE_ACCOUNT" &&
      google_sql_user.relay[0].name == "tfha-gke-h3-relay@tfha-test-project.iam" &&
      google_sql_user.relay[0].password == null &&
      google_sql_user.relay[0].deletion_policy == "ABANDON"
    )
    error_message = "default IAM relay user must be CLOUD_IAM_SERVICE_ACCOUNT named <sa>@<project>.iam with null password and deletion_policy = \"ABANDON\"."
  }

  assert {
    condition = (
      length(random_password.relay_db) == 0 &&
      length(google_secret_manager_secret.relay_db_password) == 0 &&
      length(google_secret_manager_secret_version.relay_db_password) == 0 &&
      length(google_secret_manager_secret.relay_db_dsn) == 0 &&
      length(google_secret_manager_secret_version.relay_db_dsn) == 0
    )
    error_message = "CLOUD_IAM_SERVICE_ACCOUNT mode must create zero random_password or Secret Manager password/DSN resources."
  }

  assert {
    condition = (
      output.relay_db_user == "tfha-gke-h3-relay@tfha-test-project.iam" &&
      nonsensitive(output.relay_db_password) == null &&
      output.relay_password_secret_id == null &&
      output.relay_dsn_secret_id == null &&
      output.relay_dsn_secret_version == null
    )
    error_message = "CLOUD_IAM_SERVICE_ACCOUNT mode must output relay_db_user = <sa>@<project>.iam and null password/secret outputs."
  }
}

run "enable_relay_user_iam_without_sa_email_rejected" {
  command = plan

  variables {
    enable_relay_user = true
    relay_sa_email    = null
  }

  expect_failures = [var.relay_sa_email]
}

run "enable_relay_user_iam_with_non_gsa_email_rejected" {
  command = plan

  variables {
    enable_relay_user = true
    relay_sa_email    = "not-a-gsa@example.com"
  }

  expect_failures = [var.relay_sa_email]
}

run "enable_relay_user_built_in_legacy_provisions_user_and_secrets" {
  command = plan

  variables {
    enable_relay_user = true
    relay_user_type   = "BUILT_IN"
  }

  assert {
    condition = (
      length(google_sql_user.relay) == 1 &&
      google_sql_user.relay[0].type == "BUILT_IN" &&
      google_sql_user.relay[0].name == "tfha-gke-h3-relay" &&
      google_sql_user.relay[0].deletion_policy == "ABANDON" &&
      length(random_password.relay_db) == 1 &&
      length(google_secret_manager_secret.relay_db_password) == 1 &&
      length(google_secret_manager_secret.relay_db_dsn) == 1
    )
    error_message = "BUILT_IN legacy fallback must create google_sql_user.relay named <hub_name>-relay with password and Secret Manager secrets."
  }

  assert {
    condition = (
      output.relay_db_user == "tfha-gke-h3-relay" &&
      output.relay_password_secret_id == "tfha-gke-h3-relay-db-password" &&
      output.relay_dsn_secret_id == "tfha-gke-h3-relay-db-dsn"
    )
    error_message = "BUILT_IN relay DB user and Secret Manager secret IDs must match <hub_name>-relay naming."
  }
}

run "invalid_relay_user_type_rejected" {
  command = plan

  variables {
    enable_relay_user = true
    relay_user_type   = "CLOUD_IAM_USER"
  }

  expect_failures = [var.relay_user_type]
}
