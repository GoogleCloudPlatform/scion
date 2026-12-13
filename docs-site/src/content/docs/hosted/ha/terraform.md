---
title: Multi-Hub HA with Terraform
description: Run several namespaced hubs in one GCP project on shared Cloud SQL, Filestore, and GKE Autopilot, provisioned declaratively with Terraform.
---

A declarative alternative to the manual `gcloud`/`kubectl` steps in
[Deploy on GCP (Cloud Run + GKE)](/scion/hosted/ha/setup-gcp/): a Terraform
module set that provisions several namespaced **hubs** sharing one GCP
project's infrastructure.

## Overview

Each hub is its own IAP-protected Cloud Run service with its own database,
bucket, secrets, service accounts, and GKE namespace. Several hubs share the
expensive, fixed-cost pieces of the stack:

- One Cloud SQL Postgres instance (each hub gets its own database and user)
- One Filestore share (each hub gets its own subdirectory)
- One GKE Autopilot cluster (each hub gets its own namespace, RBAC, and
  Workload Identity binding)
- One Artifact Registry repository (where operator CI/CD — such as [`deploy/cd/cloudbuild-gke-cd.yaml`](https://github.com/GoogleCloudPlatform/scion/blob/main/deploy/cd/cloudbuild-gke-cd.yaml) — builds and pushes harness-config images; in-app end-user image builds are disabled on HA hubs)

The module set is split into two Terraform roots: `shared-infra`, applied
once per project, and `hub`, applied once per hub on top of it. Hubs sharing
this infra form **one trust domain, not a hard multi-tenancy boundary** — see
the module README for exactly what is and isn't isolated between them.

The modules are safe to apply in a project that already runs other Scion
infrastructure. Every resource name derives from a prefix (`name_prefix` for
the shared layer, `hub_name` for a hub), and nothing existing is imported or
adopted: a name collision fails the apply. All IAM grants are additive
(`google_*_iam_member` only), so applying never replaces a project's existing
IAM bindings.

### Running a hub on GKE instead of Cloud Run

A third root, `hub-gke`, is a sibling of `hub` that runs one hub inside the
shared GKE Autopilot cluster instead of on Cloud Run. It installs the in-repo
[`scion-hub` Helm chart](/scion/hosted/ha/helm/) with a digest-pinned image
built from the `hub-gke` target, and puts a Terraform-owned global external
HTTPS load balancer with IAP in front of it (managed certificate, a 24-hour
backend timeout for WebSockets, and zonal standalone NEGs). DNS stays
external. It needs GKE 1.36.2-gke.3104000 or later on the shared cluster.
Cloud Run and GKE hubs share the same shared infra, naming rules, and state
layout; see
[`deploy/terraform/configurations/hub-gke/README.md`](https://github.com/GoogleCloudPlatform/scion/blob/main/deploy/terraform/configurations/hub-gke/README.md)
for the apply sequence.

To expose non-IAP webhooks, OIDC discovery/JWKS, and health probes alongside an
IAP-protected GKE hub, first enable the `hub.public_ingress` experiment on the
Hub (`scion hub experiments enable hub.public_ingress`, or
`SCION_SEED_SERVER_HUB_EXPERIMENTS=hub.public_ingress=true` on a fresh
database), and then set the optional `public_ingress_hostname` variable
(distinct from `hostname`) on `configurations/hub-gke` or `modules/hub-lb`.
When set, `modules/hub-lb` creates a second backend service with IAP disabled
targeting the same Hub NEG (`:8080`) and health check, routes
`public_ingress_hostname` in the URL map with `host_rewrite` pinned to that
hostname, and adds it as a SAN on the managed SSL certificate. `hub-gke` passes
the resulting `https://<public_ingress_hostname>` into the Helm chart's
`hub.publicIngress.url` value and exports `public_ingress_url` and
`public_ingress_dns_record` (create the external DNS `A` record pointing to the
same ALB IP). When deploying the Helm chart directly behind `modules/hub-lb`,
also list Google's ALB ranges (`130.211.0.0/22`, `35.191.0.0/16`) in
`hub.trustedProxies` (`configurations/hub-gke` does not currently expose a
`trusted_proxies` input).

:::caution[Enable `hub.public_ingress` before exposing the non-IAP backend]
Enable the `hub.public_ingress` experiment on the Hub **before** applying
`public_ingress_hostname` and publishing its DNS record. Because the ALB's
public-ingress backend disables IAP and does not strip credentials at the edge,
routing `public_ingress_hostname` while `hub.public_ingress` is off passes
requests straight to `:8080` unconfined. After enabling, confirm confinement
before sending production traffic (`curl -sI https://<public-ingress-host>/api/v1/agents | head -n 1`
must return `404`). When turning the feature off, unset
`public_ingress_hostname` (and remove the DNS record) **before** disabling
`hub.public_ingress`.
:::

See [Proxy Auth (Google IAP) — Public unauthenticated ingress](/scion/hosted/ha/auth-proxy-iap/#public-unauthenticated-ingress-webhooks-oidc-health-probes).

## When to choose it

Choose this over the manual GCP setup guide when you want:

- **More than one hub in a project**, sharing infrastructure cost-effectively
  during development, rather than provisioning a full stack per hub.
- **The whole stack as reviewable code** — a Terraform plan you and your team
  review before it touches anything, instead of a sequence of manual
  `gcloud` commands or a one-shot wizard script.
- **A repeatable teardown** with a guard that refuses to destroy shared
  infrastructure while any hub still depends on it.

Stay with the manual guide, or a single-hub tier, if you only need one hub
and prefer not to introduce a Terraform apply workflow. See
[Choosing a Mode](/scion/choosing-a-mode/) for where HA hosted sits among
Scion's run modes; for a full tier comparison including this one, see
[`docs/deploy/choosing-a-mode.md`](https://github.com/GoogleCloudPlatform/scion/blob/main/docs/deploy/choosing-a-mode.md)
in the repository.

## Getting started

The full procedure — prerequisites, the shared-infra and per-hub applies,
verification, the post-apply hub environment step, image rolls, and
teardown — lives in the repository, not duplicated here:

- [`deploy/terraform/README.md`](https://github.com/GoogleCloudPlatform/scion/blob/main/deploy/terraform/README.md) —
  the detailed module reference: every variable, module interface, and
  operational edge case.
- [`docs/deploy/terraform-ha.md`](https://github.com/GoogleCloudPlatform/scion/blob/main/docs/deploy/terraform-ha.md) —
  a short operator how-to that points into the README for detail.
- [`docs/deploy/agent-runbook-terraform-ha.md`](https://github.com/GoogleCloudPlatform/scion/blob/main/docs/deploy/agent-runbook-terraform-ha.md) —
  a step-by-step runbook for an AI agent to run the deployment end to end,
  including the plan-review gates required before every apply or destroy.

:::caution[Upgrading an existing hub]
Current `terraform-ha` modules no longer create the legacy hub-scope Secret
Manager grant or pre-create the hub's OIDC signing key: a fresh hub generates
its own key on first boot, and an existing hub keeps its migrated key. Before
applying this module version to an existing hub, finish the secret-name
migration and check the expected plan delta in
[`docs/deploy/migrate-names-cloudrun.md` §7](https://github.com/GoogleCloudPlatform/scion/blob/main/docs/deploy/migrate-names-cloudrun.md#7-for-terraform-managed-hubs-what-can-be-removed-afterward).
Applying it to a hub whose secrets have not been migrated deletes the only
copy of its OIDC signing key.
:::

After a hub is up, the [hosted user guide](/scion/hosted/user/hosted-user/)
covers connecting to it, and the rest of this Admin Guide
([Runtime Brokers & Profiles](/scion/hosted/ha/runtime-broker/),
[Kubernetes Runtime](/scion/hosted/ha/kubernetes/),
[Identity & Access (RBAC)](/scion/hosted/ha/permissions/)) covers operating
it day to day.
