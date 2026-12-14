# Plan-mode coverage for cloudsql.iam_authentication database flag.
mock_provider "google" {}

variables {
  project_id = "tfha-test-project"
  region     = "us-central1"
  network_id = "projects/tfha-test-project/global/networks/tfha-vpc"
}

run "default_enables_iam_authentication" {
  command = plan

  assert {
    condition     = var.enable_iam_authentication == true
    error_message = "enable_iam_authentication must default to true."
  }

  assert {
    condition = (
      output.database_flags["max_connections"] == "200" &&
      output.database_flags["cloudsql.iam_authentication"] == "on"
    )
    error_message = "default cloudsql-instance plan must set cloudsql.iam_authentication = on alongside max_connections."
  }
}

run "disable_iam_authentication_omits_flag" {
  command = plan

  variables {
    enable_iam_authentication = false
  }

  assert {
    condition = (
      output.database_flags["max_connections"] == "200" &&
      !contains(keys(output.database_flags), "cloudsql.iam_authentication")
    )
    error_message = "enable_iam_authentication = false must omit cloudsql.iam_authentication while preserving max_connections."
  }
}
