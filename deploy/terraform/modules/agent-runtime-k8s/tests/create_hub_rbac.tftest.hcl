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
    condition = alltrue([
      anytrue([for r in kubernetes_role.hub[0].rule : contains(r.resources, "pods/exec") && contains(r.resources, "pods/attach") && contains(r.resources, "pods/portforward") && contains(r.verbs, "create")]),
      anytrue([for r in kubernetes_role.hub[0].rule : contains(r.resources, "configmaps") && toset(r.verbs) == toset(["create", "get", "list", "delete"])]),
      anytrue([for r in kubernetes_role.hub[0].rule : contains(r.resources, "events") && toset(r.verbs) == toset(["get", "list", "watch"])]),
      anytrue([for r in kubernetes_role.hub[0].rule : contains(r.resources, "serviceaccounts") && toset(r.verbs) == toset(["get", "list"])]),
      anytrue([for r in kubernetes_role.hub[0].rule : contains(r.api_groups, "secrets-store.csi.x-k8s.io") && contains(r.resources, "secretproviderclasses") && toset(r.verbs) == toset(["create", "get", "list", "delete"])]),
    ])
    error_message = "default hub Role must grant pods/{exec,attach,portforward}, configmaps, events, read-only serviceaccounts (get/list), and secretproviderclasses."
  }
}

run "create_service_accounts_grants_create_verb" {
  command = plan

  variables {
    create_service_accounts = true
  }

  assert {
    condition = anytrue([
      for r in kubernetes_role.hub[0].rule :
      contains(r.resources, "serviceaccounts") &&
      toset(r.verbs) == toset(["get", "list", "create"]) &&
      !contains(r.verbs, "update") &&
      !contains(r.verbs, "patch") &&
      !contains(r.verbs, "delete")
    ])
    error_message = "create_service_accounts = true must grant get, list, and create (and never update/patch/delete) on serviceaccounts."
  }
}

run "disable_secret_provider_classes_omits_spc_rule" {
  command = plan

  variables {
    enable_secret_provider_classes = false
  }

  assert {
    condition = !anytrue([
      for r in kubernetes_role.hub[0].rule :
      contains(r.resources, "secretproviderclasses") ||
      contains(r.api_groups, "secrets-store.csi.x-k8s.io")
    ])
    error_message = "enable_secret_provider_classes = false must omit the secretproviderclasses rule."
  }

  assert {
    condition = alltrue([
      anytrue([for r in kubernetes_role.hub[0].rule : contains(r.resources, "events") && toset(r.verbs) == toset(["get", "list", "watch"])]),
      anytrue([for r in kubernetes_role.hub[0].rule : contains(r.resources, "serviceaccounts") && toset(r.verbs) == toset(["get", "list"])]),
    ])
    error_message = "enable_secret_provider_classes = false must preserve events and read-only serviceaccounts rules."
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
