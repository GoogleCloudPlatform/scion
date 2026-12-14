# create_hub_rbac: default true keeps the hub Role/RoleBinding (every Cloud
# Run hub); false (hub-gke, whose chart owns the hub's RBAC) creates neither
# and leaves the rest of the module alone.
mock_provider "google" {}
mock_provider "kubernetes" {}

variables {
  hub_name         = "tfha-gke-h3"
  project_id       = "tfha-test-project"
  hub_sa_email     = "tfha-gke-h3-hub@tfha-test-project.iam.gserviceaccount.com"
  hub_sa_unique_id = "115656325337183068810"
  agent_sa_email   = "tfha-gke-h3-agent@tfha-test-project.iam.gserviceaccount.com"
  nfs = {
    server     = "10.0.0.2"
    share_path = "/scion"
  }
}

run "default_creates_hub_rbac" {
  command = plan

  assert {
    condition     = length(kubernetes_role.hub) == 1 && length(kubernetes_role_binding.hub) == 1 && output.hub_rbac_created
    error_message = "default must create the hub Role and RoleBinding."
  }

  assert {
    condition     = length(kubernetes_role.hub[0].rule) == 9
    error_message = "hub Role must carry all 9 aligned RBAC rules."
  }

  assert {
    condition     = length([for r in kubernetes_role.hub[0].rule : r if toset(r.api_groups) == toset([""]) && toset(r.resources) == toset(["pods"]) && toset(r.verbs) == toset(["create", "get", "list", "watch", "delete"])]) == 1
    error_message = "hub Role must grant create/get/list/watch/delete on pods."
  }

  assert {
    condition     = length([for r in kubernetes_role.hub[0].rule : r if toset(r.api_groups) == toset([""]) && toset(r.resources) == toset(["pods/exec", "pods/attach", "pods/portforward"]) && toset(r.verbs) == toset(["create"])]) == 1
    error_message = "hub Role must grant create on pods/exec, pods/attach, and pods/portforward."
  }

  assert {
    condition     = length([for r in kubernetes_role.hub[0].rule : r if toset(r.api_groups) == toset([""]) && toset(r.resources) == toset(["pods/log"]) && toset(r.verbs) == toset(["get"])]) == 1
    error_message = "hub Role must grant get on pods/log."
  }

  assert {
    condition     = length([for r in kubernetes_role.hub[0].rule : r if toset(r.api_groups) == toset([""]) && toset(r.resources) == toset(["persistentvolumeclaims"]) && toset(r.verbs) == toset(["create", "get", "list", "delete"])]) == 1
    error_message = "hub Role must grant create/get/list/delete on persistentvolumeclaims."
  }

  assert {
    condition     = length([for r in kubernetes_role.hub[0].rule : r if toset(r.api_groups) == toset([""]) && toset(r.resources) == toset(["secrets"]) && toset(r.verbs) == toset(["create", "get", "list", "delete"])]) == 1
    error_message = "hub Role must grant create/get/list/delete on secrets."
  }

  assert {
    condition     = length([for r in kubernetes_role.hub[0].rule : r if toset(r.api_groups) == toset([""]) && toset(r.resources) == toset(["configmaps"]) && toset(r.verbs) == toset(["get", "list", "create", "delete"])]) == 1
    error_message = "hub Role must grant get/list/create/delete on configmaps."
  }

  assert {
    condition     = length([for r in kubernetes_role.hub[0].rule : r if toset(r.api_groups) == toset([""]) && toset(r.resources) == toset(["events"]) && toset(r.verbs) == toset(["get", "list", "watch"])]) == 1
    error_message = "hub Role must grant get/list/watch on events."
  }

  assert {
    condition     = length([for r in kubernetes_role.hub[0].rule : r if toset(r.api_groups) == toset([""]) && toset(r.resources) == toset(["serviceaccounts"]) && toset(r.verbs) == toset(["get", "list"])]) == 1
    error_message = "hub Role must grant read-only get/list on serviceaccounts by default (no create/update/patch/delete)."
  }

  assert {
    condition     = length([for r in kubernetes_role.hub[0].rule : r if toset(r.api_groups) == toset(["secrets-store.csi.x-k8s.io"]) && toset(r.resources) == toset(["secretproviderclasses"]) && toset(r.verbs) == toset(["create", "get", "list", "delete"])]) == 1
    error_message = "hub Role must grant create/get/list/delete on secretproviderclasses."
  }
}

run "allow_service_account_create_adds_create_verb" {
  command = plan

  variables {
    allow_service_account_create = true
  }

  assert {
    condition     = length([for r in kubernetes_role.hub[0].rule : r if toset(r.api_groups) == toset([""]) && toset(r.resources) == toset(["serviceaccounts"]) && toset(r.verbs) == toset(["get", "list", "create"])]) == 1
    error_message = "allow_service_account_create = true must grant get/list/create on serviceaccounts (never update/patch/delete)."
  }
}

run "allow_service_account_create_rejected_when_create_hub_rbac_false" {
  command = plan

  variables {
    create_hub_rbac              = false
    allow_service_account_create = true
  }

  expect_failures = [
    var.allow_service_account_create,
  ]
}

run "null_rbac_flags_use_defaults" {
  command = plan

  variables {
    create_hub_rbac              = null
    allow_service_account_create = null
  }

  assert {
    condition     = length(kubernetes_role.hub) == 1 && length(kubernetes_role_binding.hub) == 1 && output.hub_rbac_created
    error_message = "create_hub_rbac = null must fall back to default true via nullable = false."
  }

  assert {
    condition     = length([for r in kubernetes_role.hub[0].rule : r if toset(r.api_groups) == toset([""]) && toset(r.resources) == toset(["serviceaccounts"]) && toset(r.verbs) == toset(["get", "list"])]) == 1
    error_message = "allow_service_account_create = null must fall back to default false (read-only get/list on serviceaccounts)."
  }
}

run "false_create_hub_rbac_with_null_allow_service_account_create" {
  command = plan

  variables {
    create_hub_rbac              = false
    allow_service_account_create = null
  }

  assert {
    condition     = length(kubernetes_role.hub) == 0 && length(kubernetes_role_binding.hub) == 0 && !output.hub_rbac_created
    error_message = "create_hub_rbac = false with allow_service_account_create = null must fall back to false and pass validation."
  }
}

run "false_creates_no_hub_rbac" {
  command = plan

  variables {
    create_hub_rbac = false
  }

  assert {
    condition     = length(kubernetes_role.hub) == 0 && length(kubernetes_role_binding.hub) == 0 && !output.hub_rbac_created
    error_message = "create_hub_rbac = false must create neither the Role nor the RoleBinding."
  }

  assert {
    condition     = google_service_account_iam_member.agent_workload_identity_user.member == "serviceAccount:tfha-test-project.svc.id.goog[tfha-gke-h3/default]"
    error_message = "the agent Workload Identity binding is unaffected by create_hub_rbac."
  }
}
